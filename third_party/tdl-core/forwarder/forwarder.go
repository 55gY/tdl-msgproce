package forwarder

import (
	"context"
	"math/rand"
	"slices"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"
	"go.uber.org/atomic"
	"go.uber.org/zap"

	"github.com/iyear/tdl/core/dcpool"
	"github.com/iyear/tdl/core/logctx"
	"github.com/iyear/tdl/core/tmedia"
	"github.com/iyear/tdl/core/util/tutil"
)

//go:generate go-enum --values --names --flag --nocase

// Mode
// ENUM(direct, clone)
type Mode int

type Options struct {
	Pool     dcpool.Pool
	Threads  int
	Iter     Iter
	Progress Progress

	// WasSent identifies messages already sent as part of an unfinished album.
	WasSent func(from peers.Peer, id int) bool
	// OnSent reports successful sends. For a completed album, ids includes its
	// previously sent members as well.
	OnSent func(from peers.Peer, ids []int, complete bool)

	// MediaFilter 非 nil 时仅转发返回 true 的消息（合集逐成员筛选）；
	// 全部被筛掉时 Forward 返回错误。本地魔改新增。
	MediaFilter func(msg *tg.Message) bool
	// EditFunc 非 nil 时编辑消息文本：合集作用于 caption 载体成员，
	// 单转合集成员时从兄弟成员的 caption 提取。本地魔改新增。
	EditFunc func(msg *tg.Message) (string, []tg.MessageEntityClass, error)
	// ClearSpoiler 为 true 时去除媒体的剧透遮罩（spoiler）再转发。本地魔改新增。
	ClearSpoiler bool
}

type Forwarder struct {
	sent map[tuple]struct{} // used to filter grouped messages which are already sent
	rand *rand.Rand
	opts Options
}

type tuple struct {
	kind uint32
	from int64
	msg  int
}

func New(opts Options) *Forwarder {
	return &Forwarder{
		sent: make(map[tuple]struct{}),
		rand: rand.New(rand.NewSource(time.Now().UnixNano())),
		opts: opts,
	}
}

func (f *Forwarder) Forward(ctx context.Context) error {
	for f.opts.Iter.Next(ctx) {
		elem := f.opts.Iter.Value()
		if _, ok := f.sent[f.tuple(elem.From(), elem.Msg())]; ok {
			// skip grouped messages
			continue
		}

		if _, ok := elem.Msg().GetGroupedID(); ok && elem.AsGrouped() {
			grouped, err := tutil.GetGroupedMessages(ctx, f.opts.Pool.Default(ctx), elem.From().InputPeer(), elem.Msg())
			if err != nil {
				f.opts.Progress.OnAdd(elem)
				f.opts.Progress.OnDone(elem, err)
				continue
			}

			if f.opts.EditFunc != nil {
				if err := applyCaptionEdit(grouped, elem.Msg().ID, f.opts.EditFunc); err != nil {
					return errors.Wrap(err, "edit grouped caption")
				}
			}

			if f.opts.MediaFilter != nil {
				grouped = f.filterGrouped(elem, grouped)
				if len(grouped) == 0 {
					return errors.Errorf("no message matched media filter in grouped message %d", elem.Msg().ID)
				}
			}

			if err = f.forwardMessage(ctx, elem, grouped...); err != nil {
				continue
			}

			continue
		}

		if f.opts.MediaFilter != nil && !f.opts.MediaFilter(elem.Msg()) {
			return errors.Errorf("message %d does not match media filter", elem.Msg().ID)
		}

		if f.opts.EditFunc != nil {
			if err := f.applySingleCaptionEdit(ctx, elem); err != nil {
				return errors.Wrap(err, "edit caption")
			}
		}

		if err := f.forwardMessage(ctx, elem); err != nil {
			// canceled by user, so we directly return error to stop all
			if errors.Is(err, context.Canceled) {
				return err
			}
			continue
		}
	}

	return f.opts.Iter.Err()
}

// clearSpoiler 去除单条消息媒体的剧透遮罩标记。本地魔改新增。
func clearSpoiler(msg *tg.Message) {
	switch m := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		m.Spoiler = false
	case *tg.MessageMediaDocument:
		m.Spoiler = false
	}
}

// captionCarrier 返回合集中带文本的成员（caption 载体），没有返回 nil。
func captionCarrier(grouped []*tg.Message) *tg.Message {
	for _, gm := range grouped {
		if gm.Message != "" {
			return gm
		}
	}
	return nil
}

// applyCaptionEdit 对合集执行文本编辑：以 caption 载体的原文为输入，
// 结果挂到载体上（无载体时挂到链接成员），其余成员文本清空。本地魔改新增。
func applyCaptionEdit(grouped []*tg.Message, elemID int, editFunc func(msg *tg.Message) (string, []tg.MessageEntityClass, error)) error {
	if len(grouped) == 0 {
		return nil
	}
	carrier := captionCarrier(grouped)
	target := carrier
	if target == nil {
		for _, gm := range grouped {
			if gm.ID == elemID {
				target = gm
				break
			}
		}
		if target == nil {
			target = grouped[0]
		}
	}
	text, entities, err := editFunc(target)
	if err != nil {
		return err
	}
	for _, gm := range grouped {
		gm.Message, gm.Entities = "", nil
	}
	target.Message, target.Entities = text, entities
	return nil
}

// transferCaption 筛选后若保留成员无 caption，把被筛掉成员的 caption 转移到第一条保留成员。
func transferCaption(kept, grouped []*tg.Message) {
	if len(kept) == 0 || captionCarrier(kept) != nil {
		return
	}
	if carrier := captionCarrier(grouped); carrier != nil {
		kept[0].Message = carrier.Message
		kept[0].Entities = carrier.Entities
	}
}

// applySingleCaptionEdit 单条转发时的文本编辑：消息属于合集且自身无文本时，
// 拉取兄弟成员定位 caption 载体，以其原文为输入编辑，结果挂到本条。本地魔改新增。
func (f *Forwarder) applySingleCaptionEdit(ctx context.Context, elem Elem) error {
	msg := elem.Msg()
	if msg.Message == "" {
		if _, ok := msg.GetGroupedID(); ok {
			grouped, err := tutil.GetGroupedMessages(ctx, f.opts.Pool.Default(ctx), elem.From().InputPeer(), msg)
			if err == nil {
				if carrier := captionCarrier(grouped); carrier != nil {
					text, entities, err := f.opts.EditFunc(carrier)
					if err != nil {
						return err
					}
					msg.Message, msg.Entities = text, entities
					return nil
				}
			}
		}
	}
	text, entities, err := f.opts.EditFunc(msg)
	if err != nil {
		return err
	}
	msg.Message, msg.Entities = text, entities
	return nil
}

// filterGrouped 按 MediaFilter 筛选合集成员；被筛掉的链接成员若带 caption
// （如 Edit 后的标签+来源），转移到保留下来的第一条上。本地魔改新增。
func (f *Forwarder) filterGrouped(elem Elem, grouped []*tg.Message) []*tg.Message {
	kept := make([]*tg.Message, 0, len(grouped))
	for _, gm := range grouped {
		if f.opts.MediaFilter(gm) {
			kept = append(kept, gm)
		}
		f.sent[f.tuple(elem.From(), gm)] = struct{}{}
	}
	transferCaption(kept, grouped)
	return kept
}

func (f *Forwarder) forwardMessage(ctx context.Context, elem Elem, grouped ...*tg.Message) (rerr error) {
	if f.opts.ClearSpoiler {
		clearSpoiler(elem.Msg())
		for _, gm := range grouped {
			clearSpoiler(gm)
		}
	}
	allGrouped := grouped
	wasSent := f.opts.WasSent
	if !elem.AsDryRun() && wasSent != nil {
		switch {
		case len(grouped) == 0:
			if wasSent(elem.From(), elem.Msg().ID) {
				return nil
			}
		default:
			grouped = slices.DeleteFunc(slices.Clone(grouped), func(msg *tg.Message) bool {
				return wasSent(elem.From(), msg.ID)
			})
			if len(grouped) == 0 {
				f.recordAlbum(elem.From(), allGrouped)
				return nil
			}
		}
	}

	var sentIDs []int
	f.opts.Progress.OnAdd(elem)
	defer func() {
		f.sent[f.tuple(elem.From(), elem.Msg())] = struct{}{}

		// grouped message also should be marked as sent
		for _, m := range allGrouped {
			f.sent[f.tuple(elem.From(), m)] = struct{}{}
		}
		f.opts.Progress.OnDone(elem, rerr)

		if rerr == nil && f.opts.OnSent != nil && !elem.AsDryRun() {
			switch {
			case len(allGrouped) == 0:
				f.opts.OnSent(elem.From(), []int{elem.Msg().ID}, true)
			case len(sentIDs) == len(grouped):
				f.recordAlbum(elem.From(), allGrouped)
			case len(sentIDs) > 0:
				f.opts.OnSent(elem.From(), sentIDs, false)
			}
		}
	}()

	log := logctx.From(ctx).With(
		zap.Int64("from", elem.From().ID()),
		zap.Int64("to", elem.To().ID()),
		zap.Int("message", elem.Msg().ID))

	// used for clone progress
	totalSize, err := mediaSizeSum(elem.Msg(), grouped...)
	if err != nil {
		return errors.Wrap(err, "media total size")
	}
	done := atomic.NewInt64(0)

	forwardTextOnly := func(msg *tg.Message) error {
		if msg.Message == "" {
			return errors.Errorf("empty message content, skip send: %d", msg.ID)
		}
		req := &tg.MessagesSendMessageRequest{
			NoWebpage:              false,
			Silent:                 elem.AsSilent(),
			Background:             false,
			ClearDraft:             false,
			Noforwards:             false,
			UpdateStickersetsOrder: false,
			Peer:                   elem.To().InputPeer(),
			ReplyTo:                getReplyTo(elem.Thread()),
			Message:                msg.Message,
			RandomID:               f.rand.Int63(),
			ReplyMarkup:            msg.ReplyMarkup,
			Entities:               msg.Entities,
			ScheduleDate:           0,
			SendAs:                 nil,
		}
		req.SetFlags()

		if _, err := f.forwardClient(ctx, elem).MessagesSendMessage(ctx, req); err != nil {
			return errors.Wrap(err, "send message")
		}
		return nil
	}

	convForwardedMedia := func(msg *tg.Message) (tg.InputMediaClass, error) {
		if _, hasMedia := msg.GetMedia(); !hasMedia {
			// media can't be forwarded via simple copy(it depends on the server ids)
			// if it's not a media message, just break and send text copy
			return nil, errors.Errorf("message %d is not a media message", msg.ID)
		}

		// if it's a media message, but it's not protected, convert it to InputMediaClass
		// or if it's protected, but it doesn't contain photo or document,

		// we should clone photo and document via re-upload, it will be banned if we forward it directly.
		// but other media can be forwarded directly via copy
		if (!protectedDialog(elem.From()) && !protectedMessage(msg)) || !photoOrDocument(msg.Media) {
			media, ok := tmedia.ConvInputMedia(msg.Media)
			if !ok {
				return nil, errors.Errorf("can't convert message %d to input class directly", msg.ID)
			}
			return media, nil
		}

		media, ok := tmedia.GetMedia(msg)
		if !ok {
			log.Warn("Can't get media from message",
				zap.Int64("peer", elem.From().ID()),
				zap.Int("message", msg.ID))

			// unsupported re-upload media
			return nil, errors.Errorf("unsupported media %T", msg.Media)
		}

		mediaFile, err := f.cloneMedia(ctx, cloneOptions{
			elem:  elem,
			media: media,
			progress: &wrapProgress{
				elem:     elem,
				progress: f.opts.Progress,
				done:     done,
				total:    totalSize * 2,
			},
		}, elem.AsDryRun())
		if err != nil {
			return nil, errors.Wrap(err, "clone media")
		}

		var inputMedia tg.InputMediaClass
		// now we only have to process cloned photo or document
		switch m := msg.Media.(type) {
		case *tg.MessageMediaPhoto:
			photo := &tg.InputMediaUploadedPhoto{
				Spoiler:    m.Spoiler,
				File:       mediaFile,
				TTLSeconds: m.TTLSeconds,
			}
			photo.SetFlags()

			inputMedia = photo
		case *tg.MessageMediaDocument:
			doc, ok := m.Document.AsNotEmpty()
			if !ok {
				return nil, errors.Errorf("empty document %d", msg.ID)
			}

			document := &tg.InputMediaUploadedDocument{
				NosoundVideo: false, // do not set
				ForceFile:    false, // do not set
				Spoiler:      m.Spoiler,
				File:         mediaFile,
				MimeType:     doc.MimeType,
				Attributes:   doc.Attributes,
				Stickers:     nil, // do not set
				TTLSeconds:   0,   // do not set
			}

			if thumb, ok := tmedia.GetDocumentThumb(doc); ok {
				thumbFile, err := f.cloneMedia(ctx, cloneOptions{
					elem:     elem,
					media:    thumb,
					progress: nopProgress{},
				}, elem.AsDryRun())
				if err != nil {
					return nil, errors.Wrap(err, "clone thumb")
				}

				document.Thumb = thumbFile
			}

			document.SetFlags()

			inputMedia = document
		default:
			return nil, errors.Errorf("unsupported media %T", msg.Media)
		}

		// note that they must be separately uploaded using messages uploadMedia first,
		// using raw inputMediaUploaded* constructors is not supported.
		messageMedia, err := f.forwardClient(ctx, elem).MessagesUploadMedia(ctx, &tg.MessagesUploadMediaRequest{
			Peer:  elem.To().InputPeer(),
			Media: inputMedia,
		})
		if err != nil {
			return nil, errors.Wrap(err, "upload media")
		}

		inputMedia, ok = tmedia.ConvInputMedia(messageMedia)
		if !ok && !elem.AsDryRun() {
			return nil, errors.Errorf("can't convert uploaded media to input class")
		}

		return inputMedia, nil
	}

	switch elem.Mode() {
	case ModeDirect:
		// it can be forwarded via API
		if !protectedDialog(elem.From()) && !protectedMessage(elem.Msg()) {
			directForward := func(ids ...int) error {
				randIDs := make([]int64, 0, len(ids))
				for range ids {
					randIDs = append(randIDs, f.rand.Int63())
				}

				req := &tg.MessagesForwardMessagesRequest{
					Silent:            elem.AsSilent(),
					Background:        false,
					WithMyScore:       false,
					DropAuthor:        false,
					DropMediaCaptions: false,
					Noforwards:        false,
					FromPeer:          elem.From().InputPeer(),
					ID:                ids,
					RandomID:          randIDs,
					ToPeer:            elem.To().InputPeer(),
					TopMsgID:          elem.Thread(),
					ScheduleDate:      0,
					SendAs:            nil,
				}
				req.SetFlags()
				if _, err := f.forwardClient(ctx, elem).MessagesForwardMessages(ctx, req); err != nil {
					return errors.Wrap(err, "directly forward")
				}
				return nil
			}

			if len(grouped) > 0 {
				ids := make([]int, 0, len(grouped))
				for _, m := range grouped {
					ids = append(ids, m.ID)
				}

				if err = directForward(ids...); err != nil {
					goto fallback
				}

				sentIDs = ids
				return nil
			}

			if err = directForward(elem.Msg().ID); err != nil {
				goto fallback
			}
			return nil
		}
	fallback:
		fallthrough
	case ModeClone:
		if len(grouped) > 0 {
			media := make([]tg.InputSingleMedia, 0, len(grouped))
			sentIDs = make([]int, 0, len(grouped))
			for _, gm := range grouped {
				m, err := convForwardedMedia(gm)
				if err != nil {
					log.Debug("Can't convert forwarded media", zap.Error(err))
					continue
				}

				single := tg.InputSingleMedia{
					Media:    m,
					RandomID: f.rand.Int63(),
					Message:  gm.Message,
					Entities: gm.Entities,
				}
				single.SetFlags()

				media = append(media, single)
				sentIDs = append(sentIDs, gm.ID)
			}

			if len(media) > 0 {
				req := &tg.MessagesSendMultiMediaRequest{
					Silent:                 elem.AsSilent(),
					Background:             false,
					ClearDraft:             false,
					Noforwards:             false,
					UpdateStickersetsOrder: false,
					Peer:                   elem.To().InputPeer(),
					ReplyTo:                getReplyTo(elem.Thread()),
					MultiMedia:             media,
					ScheduleDate:           0,
					SendAs:                 nil,
				}
				req.SetFlags()
				if _, err := f.forwardClient(ctx, elem).MessagesSendMultiMedia(ctx, req); err != nil {
					return errors.Wrap(err, "send multi media")
				}
				return nil
			}

			if !elem.AsDryRun() && wasSent != nil && wasSent(elem.From(), elem.Msg().ID) {
				return errors.New("can't convert remaining album media")
			}
			sentIDs = append(sentIDs, elem.Msg().ID)
			return forwardTextOnly(elem.Msg())
		}

		media, err := convForwardedMedia(elem.Msg())
		if err != nil {
			log.Debug("Can't convert forwarded media", zap.Error(err))
			return forwardTextOnly(elem.Msg())
		}
		// send text copy with forwarded media
		req := &tg.MessagesSendMediaRequest{
			Silent:                 elem.AsSilent(),
			Background:             false,
			ClearDraft:             false,
			Noforwards:             false,
			UpdateStickersetsOrder: false,
			Peer:                   elem.To().InputPeer(),
			ReplyTo:                getReplyTo(elem.Thread()),
			Media:                  media,
			Message:                elem.Msg().Message,
			RandomID:               rand.Int63(),
			ReplyMarkup:            elem.Msg().ReplyMarkup,
			Entities:               elem.Msg().Entities,
			ScheduleDate:           0,
			SendAs:                 nil,
		}
		req.SetFlags()

		if _, err := f.forwardClient(ctx, elem).MessagesSendMedia(ctx, req); err != nil {
			return errors.Wrap(err, "send single media")
		}
		return nil
	}

	return errors.Errorf("unsupported mode %v", elem.Mode())
}

func (f *Forwarder) tuple(peer peers.Peer, msg *tg.Message) tuple {
	return tuple{
		kind: peer.InputPeer().TypeID(),
		from: peer.ID(),
		msg:  msg.ID,
	}
}

func (f *Forwarder) recordAlbum(from peers.Peer, messages []*tg.Message) {
	if f.opts.OnSent == nil {
		return
	}
	ids := make([]int, 0, len(messages))
	for _, msg := range messages {
		ids = append(ids, msg.ID)
	}
	f.opts.OnSent(from, ids, true)
}

type nopInvoker struct{}

func (n nopInvoker) Invoke(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
	return nil
}

type nopProgress struct{}

func (nopProgress) add(_ int64) {}

type wrapProgress struct {
	elem     Elem
	progress ProgressClone
	done     *atomic.Int64
	total    int64
}

func (w *wrapProgress) add(n int64) {
	w.progress.OnClone(w.elem, ProgressState{
		Done:  w.done.Add(n),
		Total: w.total,
	})
}

func (f *Forwarder) forwardClient(ctx context.Context, elem Elem) *tg.Client {
	if elem.AsDryRun() {
		return tg.NewClient(nopInvoker{})
	}

	return f.opts.Pool.Default(ctx)
}

func protectedDialog(peer peers.Peer) bool {
	switch p := peer.(type) {
	case peers.Chat:
		return p.Raw().GetNoforwards()
	case peers.Channel:
		return p.Raw().GetNoforwards()
	}

	return false
}

func protectedMessage(msg *tg.Message) bool {
	return msg.GetNoforwards()
}

func photoOrDocument(media tg.MessageMediaClass) bool {
	switch media.(type) {
	case *tg.MessageMediaPhoto, *tg.MessageMediaDocument:
		return true
	default:
		return false
	}
}

func mediaSizeSum(msg *tg.Message, grouped ...*tg.Message) (int64, error) {
	if len(grouped) > 0 {
		total := int64(0)
		for _, gm := range grouped {
			m, ok := tmedia.GetMedia(gm)
			if !ok {
				return 0, errors.Errorf("can't get media from message %d", gm.ID)
			}
			total += m.Size
		}

		return total, nil
	}

	m, ok := tmedia.GetMedia(msg)
	if !ok { // maybe it's a text only message
		return 0, nil
	}

	return m.Size, nil
}

func getReplyTo(thread int) tg.InputReplyToClass {
	replyTo := &tg.InputReplyToMessage{
		ReplyToMsgID: thread,
	}
	replyTo.SetFlags()

	return replyTo
}
