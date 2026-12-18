package forward

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"github.com/go-faster/errors"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"
	pw "github.com/jedib0t/go-pretty/v6/progress"
	"github.com/spf13/viper"
	"go.uber.org/multierr"

	"github.com/iyear/tdl/app/internal/tctx"
	"github.com/iyear/tdl/core/dcpool"
	"github.com/iyear/tdl/core/forwarder"
	"github.com/iyear/tdl/core/storage"
	"github.com/iyear/tdl/core/tclient"
	"github.com/iyear/tdl/core/util/tutil"
	"github.com/iyear/tdl/pkg/consts"
	"github.com/iyear/tdl/pkg/prog"
	"github.com/iyear/tdl/pkg/texpr"
	"github.com/iyear/tdl/pkg/tmessage"
)

type Options struct {
	From   []string
	To     string
	Edit   string
	Mode   forwarder.Mode
	Silent bool
	DryRun bool
	Single bool
	Desc   bool

	Continue, Restart bool

	// 以下为本地魔改新增：显式参数与回调，零值时回退 viper/原行为，
	// 供扩展等没有 CLI viper 默认值的场景使用。
	EditFunc     func(msg *tg.Message) (string, []tg.MessageEntityClass, error)
	MediaFilter  func(msg *tg.Message) bool
	ClearSpoiler bool
	Progress     forwarder.Progress
	PoolSize     int64
	Threads      int
	Delay        time.Duration
}

func Run(ctx context.Context, c *telegram.Client, kvd storage.Storage, opts Options) (rerr error) {
	if opts.To == "-" || opts.Edit == "-" {
		fg := texpr.NewFieldsGetter(nil)

		fields, err := fg.Walk(exprEnv(nil, nil))
		if err != nil {
			return fmt.Errorf("failed to walk fields: %w", err)
		}

		fmt.Print(fg.Sprint(fields, true))
		return nil
	}

	if kvd == nil {
		kvd = storage.NewMemory()
	}
	ctx = tctx.WithKV(ctx, kvd)

	poolSize := opts.PoolSize
	if poolSize == 0 {
		poolSize = int64(viper.GetInt(consts.FlagPoolSize))
	}
	if poolSize == 0 {
		poolSize = 8
	}
	threads := opts.Threads
	if threads == 0 {
		threads = viper.GetInt(consts.FlagThreads)
	}
	if threads == 0 {
		threads = 4
	}
	delay := opts.Delay
	if delay == 0 {
		delay = viper.GetDuration(consts.FlagDelay)
	}

	pool := dcpool.NewPool(c,
		poolSize,
		tclient.NewDefaultMiddlewares(ctx, viper.GetDuration(consts.FlagReconnectTimeout))...)
	defer multierr.AppendInvoke(&rerr, multierr.Close(pool))

	ctx = tctx.WithPool(ctx, pool)

	dialogs, err := collectDialogs(ctx, opts.From, opts.Desc)
	if err != nil {
		return errors.Wrap(err, "collect dialogs")
	}

	manager := peers.Options{Storage: storage.NewPeers(kvd)}.Build(pool.Default(ctx))

	to, target, err := resolveDest(ctx, manager, opts.To)
	if err != nil {
		return errors.Wrap(err, "resolve dest peer")
	}

	edit, err := resolveEdit(opts.Edit)
	if err != nil {
		return errors.Wrap(err, "resolve edit")
	}

	total := totalMessages(dialogs)
	iterOpts := iterOptions{
		manager:    manager,
		pool:       pool,
		to:         to,
		edit:       edit,
		forceClone: opts.EditFunc != nil,
		dialogs:    dialogs,
		mode:       opts.Mode,
		silent:     opts.Silent,
		dryRun:     opts.DryRun,
		grouped:    !opts.Single,
		delay:      delay,
	}
	fwOpts := forwarder.Options{
		Pool:         pool,
		Threads:      threads,
		MediaFilter:  opts.MediaFilter,
		EditFunc:     opts.EditFunc,
		ClearSpoiler: opts.ClearSpoiler,
	}
	if !opts.DryRun && total > 0 {
		checkpointKey := forwardResumeKey(iterOpts, target)
		finished, err := loadProgress(ctx, kvd, checkpointKey, opts)
		if err != nil {
			return err
		}
		iterOpts.finished = finished
		fwOpts.WasSent = finished.wasSent
		// 本地魔改：每次记录后立即落盘，进程被杀/重启也能续传
		fwOpts.OnSent = func(from peers.Peer, ids []int, complete bool) {
			finished.record(from, ids, complete)
			_ = saveProgress(context.WithoutCancel(ctx), kvd, checkpointKey, finished)
		}
		total -= finished.countCompleted(dialogs)

		defer func() {
			multierr.AppendInto(&rerr, finishProgress(context.WithoutCancel(ctx), kvd, checkpointKey, finished, rerr))
		}()
	}

	fwOpts.Iter = newIter(iterOpts)
	if opts.Progress != nil {
		fwOpts.Progress = opts.Progress
	} else {
		fwProgress := prog.New(pw.FormatNumber)
		fwProgress.SetNumTrackersExpected(total)
		if !viper.GetBool(consts.FlagDisableProgressPS) {
			prog.EnablePS(ctx, fwProgress)
		}
		fwOpts.Progress = newProgress(fwProgress)
		go fwProgress.Render()
		defer prog.Wait(ctx, fwProgress)
	}

	return forwarder.New(fwOpts).Forward(ctx)
}

func collectDialogs(ctx context.Context, input []string, desc bool) ([]*tmessage.Dialog, error) {
	var dialogs []*tmessage.Dialog

	for _, p := range input {
		var (
			d   []*tmessage.Dialog
			err error
		)

		switch {
		case strings.HasPrefix(p, "http"):
			d, err = tmessage.Parse(tmessage.FromURL(ctx, tctx.Pool(ctx), tctx.KV(ctx), []string{p}))
			if err != nil {
				return nil, errors.Wrap(err, "parse from url")
			}
		default:
			d, err = tmessage.Parse(tmessage.FromFile(ctx, tctx.Pool(ctx), tctx.KV(ctx), []string{p}, false))
			if err != nil {
				return nil, errors.Wrap(err, "parse from file")
			}
		}

		if desc {
			for _, dd := range d {
				for i, j := 0, len(dd.Messages)-1; i < j; i, j = i+1, j-1 {
					dd.Messages[i], dd.Messages[j] = dd.Messages[j], dd.Messages[i]
				}
			}
		}

		dialogs = append(dialogs, d...)
	}

	return dialogs, nil
}

// resolveDest compiles the destination and returns the resolved peer for a direct CHAT argument.
func resolveDest(ctx context.Context, manager *peers.Manager, input string) (*vm.Program, tg.InputPeerClass, error) {
	compile := func(i string, peer tg.InputPeerClass) (*vm.Program, tg.InputPeerClass, error) {
		// we pass empty peer and message to enable type checking
		program, err := expr.Compile(i, expr.Env(exprEnv(nil, nil)))
		return program, peer, err
	}

	// default
	if input == "" {
		return compile(`""`, nil)
	}

	// file
	if exp, err := os.ReadFile(input); err == nil {
		return compile(string(exp), nil)
	}

	// chat
	if peer, err := tutil.GetInputPeer(ctx, manager, input); err == nil {
		// convert to const string
		return compile(fmt.Sprintf(`"%s"`, input), peer.InputPeer())
	}

	// text
	return compile(input, nil)
}

// resolveEdit returns nil if input is empty, otherwise it returns a vm.Program. It can be a text or a file based on expression engine.
func resolveEdit(input string) (*vm.Program, error) {
	compile := func(i string) (*vm.Program, error) {
		// we pass empty peer and message to enable type checking
		return expr.Compile(i, expr.Env(exprEnv(nil, nil)), expr.AsKind(reflect.String))
	}

	// no edit, nil program
	if input == "" {
		return nil, nil
	}

	// file
	if exp, err := os.ReadFile(input); err == nil {
		return compile(string(exp))
	}

	// text
	return compile(input)
}

func totalMessages(dialogs []*tmessage.Dialog) int {
	var total int
	for _, d := range dialogs {
		total += len(d.Messages)
	}
	return total
}
