// tdl-msgproce - Bot 批量任务并发执行
package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/gotd/td/tg"
)

// batchRunner 统一的批量任务执行器：有限并发、状态消息节流刷新。
// grouped 为 true 时状态文本按组窗口显示（JSON 大批量），否则显示全部任务。
type batchRunner struct {
	p       *MessageProcessor
	bot     *tgbotapi.BotAPI
	batch   *BatchTask
	target  *int64
	grouped bool

	keyboard tgbotapi.InlineKeyboardMarkup

	mu         sync.Mutex
	lastUpdate time.Time
	lastText   string
}

func (r *batchRunner) statusText() string {
	if r.grouped {
		// 窗口跟随第一个未完成任务所在的组（每组 5 条）
		start := 0
		for i, task := range r.batch.Tasks {
			if task.Status == "pending" || task.Status == "running" {
				start = i / 5 * 5
				break
			}
			start = i / 5 * 5
		}
		end := start + 5
		if end > len(r.batch.Tasks) {
			end = len(r.batch.Tasks)
		}
		return r.p.buildGroupedBatchStatusText(r.batch.BatchID, r.batch.Tasks, start, end)
	}
	return r.p.buildBatchStatusText(r.batch.BatchID, r.batch.Tasks)
}

// refresh 节流刷新状态消息；force 时立即刷新。文本未变化时跳过，避免 Bot 编辑频率限制。
func (r *batchRunner) refresh(force bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !force && time.Since(r.lastUpdate) < time.Second {
		return
	}
	text := r.statusText()
	if text == r.lastText && !force {
		return
	}
	r.lastText = text
	r.lastUpdate = time.Now()
	r.p.updateBotMessageWithKeyboard(r.bot, r.batch.StatusMsg.Chat.ID, r.batch.StatusMsg.MessageID, text, r.keyboard)
}

func (r *batchRunner) runTask(ctx context.Context, task *ForwardTask) {
	task.CancelMutex.Lock()
	cancelled := task.Cancelled
	task.CancelMutex.Unlock()
	if cancelled || ctx.Err() != nil {
		task.Status = "cancelled"
		task.Error = "批次已终止"
		r.refresh(true)
		return
	}

	task.Status = "running"
	task.Progress = 0
	if task.Type == "twitter_download" {
		task.Stage = "下载中"
	}
	r.refresh(true)

	lastPercent := -1
	onProgress := func(percent int, line string) {
		task.Progress = percent
		if task.Type == "twitter_download" {
			if percent >= 15 {
				task.Stage = "上传中"
			} else {
				task.Stage = "下载中"
			}
		}
		if percent != lastPercent {
			task.ProgressMutex.Lock()
			task.ProgressLines = append(task.ProgressLines, fmt.Sprintf("%d%% - %s", percent, line))
			if len(task.ProgressLines) > 5 {
				task.ProgressLines = task.ProgressLines[len(task.ProgressLines)-5:]
			}
			task.ProgressMutex.Unlock()
			lastPercent = percent
		}
		r.refresh(false)
	}

	var err error
	if task.Type == "twitter_download" {
		err = r.p.processTwitterLink(ctx, task.Link, task.Caption, onProgress)
	} else {
		var mediaFilter func(msg *tg.Message) bool
		if task.VideoOnly {
			mediaFilter = isVideoMessage
		}
		err = r.p.forwardFromLink(ctx, task.Link, r.target, onProgress,
			!task.Album && !task.VideoOnly, r.p.botEditFunc(task.Link, task.Tags), mediaFilter)
	}

	switch {
	case ctx.Err() != nil:
		task.Status = "cancelled"
		task.Error = "用户终止"
	case err != nil:
		task.Status = "failed"
		task.Error = err.Error()
		fmt.Printf("❌ %s失败 (taskID=%d, link=%s): %v\n", taskTypeLabel(task.Type), task.ID, task.Link, err)
	default:
		task.Status = "completed"
		task.Progress = 100
		atomic.AddInt64(&r.p.forwardCount, 1)
		fmt.Printf("✅ %s成功 (taskID=%d, link=%s)\n", taskTypeLabel(task.Type), task.ID, task.Link)
	}
	r.refresh(true)
}

// executeTasks 并发执行批次任务（并发数 bot.task_concurrency，默认 3）。
// target 为 nil 时用配置默认目标；grouped 为 JSON 大批量的分组显示模式。
func (p *MessageProcessor) executeTasks(ctx context.Context, bot *tgbotapi.BotAPI, taskManager *TaskManager, batch *BatchTask, target *int64, grouped bool) {
	defer taskManager.RemoveBatch(batch.UserID, batch.BatchID)

	r := &batchRunner{
		p:       p,
		bot:     bot,
		batch:   batch,
		target:  target,
		grouped: grouped,
		keyboard: tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("🛑 终止所有任务", fmt.Sprintf("cancel_batch_%d_%d", batch.UserID, batch.BatchID)),
			),
		),
	}

	concurrency := p.config.Bot.TaskConcurrency
	if concurrency <= 0 {
		concurrency = 3
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, task := range batch.Tasks {
		wg.Add(1)
		go func(task *ForwardTask) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				task.Status = "cancelled"
				task.Error = "批次已终止"
				r.refresh(true)
				return
			}
			r.runTask(ctx, task)
		}(task)
	}
	wg.Wait()

	var completed, failed, cancelled int
	for _, task := range batch.Tasks {
		switch task.Status {
		case "completed":
			completed++
		case "failed":
			failed++
		case "cancelled":
			cancelled++
		}
	}
	finalText := fmt.Sprintf("📦 批次 #%d 已完成\n\n"+
		"总计: %d个任务\n"+
		"✅ 成功: %d\n"+
		"⚠️ 失败: %d\n"+
		"❌ 取消: %d\n\n"+
		"耗时: %v",
		batch.BatchID,
		len(batch.Tasks),
		completed,
		failed,
		cancelled,
		time.Since(batch.StartTime).Round(time.Second),
	)
	p.updateBotMessage(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, finalText)
}
