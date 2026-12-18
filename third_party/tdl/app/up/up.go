package up

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"github.com/fatih/color"
	"github.com/gabriel-vasile/mimetype"
	"github.com/go-faster/errors"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/peers"
	"github.com/spf13/viper"
	"go.uber.org/multierr"
	"go.uber.org/zap"

	"github.com/iyear/tdl/core/dcpool"
	"github.com/iyear/tdl/core/logctx"
	"github.com/iyear/tdl/core/storage"
	"github.com/iyear/tdl/core/tclient"
	"github.com/iyear/tdl/core/uploader"
	"github.com/iyear/tdl/core/util/tutil"
	"github.com/iyear/tdl/pkg/consts"
	"github.com/iyear/tdl/pkg/prog"
	"github.com/iyear/tdl/pkg/texpr"
	"github.com/iyear/tdl/pkg/utils"
)

type Options struct {
	Chat     string
	Thread   int
	To       string
	Paths    []string
	Includes []string
	Excludes []string
	Remove   bool
	Photo    bool
	Caption  string

	// 以下为本地魔改新增：显式参数与回调，零值时回退 viper/原行为。
	CaptionHTML string            // 非空时作为字面 HTML caption，替代 Caption 表达式
	Progress    uploader.Progress // 非 nil 时用回调报告进度，不渲染进度条
	PoolSize    int64             // 0 回退 viper，仍为 0 用 8
	Threads     int               // 0 回退 viper，仍为 0 用 4
	Limit       int               // 0 回退 viper，仍为 0 用 2
	Delay       time.Duration     // 0 回退 viper
}

type Env struct {
	FilePath  string `comment:"File path"`
	FileName  string `comment:"File name"`
	FileExt   string `comment:"File extension"`
	ThumbPath string `comment:"Thumbnail path"`
	MIME      string `comment:"File mime type"`
}

func Run(ctx context.Context, c *telegram.Client, kvd storage.Storage, opts Options) (rerr error) {
	if opts.To == "-" || opts.Caption == "-" {
		fg := texpr.NewFieldsGetter(nil)

		fields, err := fg.Walk(exprEnv(context.Background(), nil))
		if err != nil {
			return fmt.Errorf("failed to walk fields: %w", err)
		}

		fmt.Print(fg.Sprint(fields, true))
		return nil
	}

	files, err := walk(opts.Paths, opts.Includes, opts.Excludes)
	if err != nil {
		return err
	}

	color.Blue("Files count: %d", len(files))

	if kvd == nil {
		kvd = storage.NewMemory()
	}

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
	limit := opts.Limit
	if limit == 0 {
		limit = viper.GetInt(consts.FlagLimit)
	}
	if limit == 0 {
		limit = 2
	}
	delay := opts.Delay
	if delay == 0 {
		delay = viper.GetDuration(consts.FlagDelay)
	}

	pool := dcpool.NewPool(c,
		poolSize,
		tclient.NewDefaultMiddlewares(ctx, viper.GetDuration(consts.FlagReconnectTimeout))...)
	defer multierr.AppendInvoke(&rerr, multierr.Close(pool))

	manager := peers.Options{Storage: storage.NewPeers(kvd)}.Build(pool.Default(ctx))

	to, err := resolveDest(ctx, manager, opts.To)
	if err != nil {
		return errors.Wrap(err, "get target peer")
	}

	caption, err := resolveCaption(ctx, opts.Caption)
	if err != nil {
		return errors.Wrap(err, "get caption")
	}

	progress := opts.Progress
	if progress == nil {
		upProgress := prog.New(utils.Byte.FormatBinaryBytes)
		upProgress.SetNumTrackersExpected(len(files))
		prog.EnablePS(ctx, upProgress)
		progress = newProgress(upProgress)
		go upProgress.Render()
		defer prog.Wait(ctx, upProgress)
	}

	options := uploader.Options{
		Client:   pool.Default(ctx),
		Threads:  threads,
		Iter:     newIter(files, to, caption, opts.CaptionHTML, opts.Chat, opts.Thread, opts.Photo, opts.Remove, delay, manager),
		Progress: progress,
	}

	up := uploader.New(options)

	return up.Upload(ctx, limit)
}

func resolveDest(ctx context.Context, manager *peers.Manager, input string) (*vm.Program, error) {
	compile := func(i string) (*vm.Program, error) {
		return expr.Compile(i, expr.Env(exprEnv(ctx, nil)))
	}

	if input == "" {
		return compile(`""`)
	}

	if exp, err := os.ReadFile(input); err == nil {
		return compile(string(exp))
	}

	if _, err := tutil.GetInputPeer(ctx, manager, input); err == nil {
		return compile(fmt.Sprintf(`"%s"`, input))
	}

	return compile(input)
}

func resolveCaption(ctx context.Context, input string) (*vm.Program, error) {
	compile := func(i string) (*vm.Program, error) {
		// we pass empty peer and message to enable type checking
		return expr.Compile(i, expr.Env(exprEnv(ctx, nil)), expr.AsKind(reflect.String))
	}

	// default
	if input == "" {
		return compile(`""`)
	}

	// file
	if exp, err := os.ReadFile(input); err == nil {
		return compile(string(exp))
	}

	// text
	return compile(input)
}

func exprEnv(ctx context.Context, file *File) Env {
	if file == nil {
		return Env{}
	}

	extension := filepath.Ext(file.File)
	filename := strings.TrimSuffix(filepath.Base(file.File), extension)
	mime, err := mimetype.DetectFile(file.File)
	if err != nil {
		mime = &mimetype.MIME{}
		logctx.From(ctx).Error("detect file mime", zap.Error(err))
	}

	return Env{
		FilePath:  file.File,
		FileName:  filename,
		FileExt:   extension,
		ThumbPath: file.Thumb,
		MIME:      mime.String(),
	}
}
