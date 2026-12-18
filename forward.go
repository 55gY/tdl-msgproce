// tdl-msgproce - 消息转发功能核心实现
//
// 日志输出规范：
// - 使用 fmt.Printf() 输出用户可见的日志信息
// - 调试日志使用 // fmt.Printf() 注释格式
// - 不使用 zap 日志库

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/gotd/td/telegram/message/entity"
	msghtml "github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/tg"
	"github.com/iyear/tdl/app/forward"
	"github.com/iyear/tdl/core/forwarder"
	"github.com/iyear/tdl/core/storage"
)

// forwardProgress 把 tdl forwarder 的结构化进度回调转成百分比回调。
// 引用复用转发是瞬时完成的，百分比主要反映保护内容下载重传进度。
type forwardProgress struct {
	onProgress func(percent int, line string)
	mu         sync.Mutex
	last       int
}

func (fp *forwardProgress) report(percent int, line string) {
	if fp.onProgress == nil {
		return
	}
	fp.mu.Lock()
	if percent < fp.last {
		percent = fp.last
	}
	fp.last = percent
	fp.mu.Unlock()
	fp.onProgress(percent, line)
}

func (fp *forwardProgress) OnAdd(forwarder.Elem) { fp.report(0, "转发中") }

func (fp *forwardProgress) OnClone(_ forwarder.Elem, state forwarder.ProgressState) {
	if state.Total > 0 {
		fp.report(int(state.Done*100/state.Total), "转发中")
	}
}

func (fp *forwardProgress) OnDone(_ forwarder.Elem, err error) {
	if err == nil {
		fp.report(100, "转发完成")
	}
}

var hashtagRegexp = regexp.MustCompile(`#[^\s#]+`)

// buildCaptionHTML 构造克隆后的 caption（HTML）：原文 #标签 + 自定义标签（去重）+ 可选后缀（如来源链接）
func buildCaptionHTML(msg *tg.Message, customTags []string, suffix string) string {
	seen := make(map[string]struct{})
	var tags []string
	add := func(t string) {
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		tags = append(tags, html.EscapeString(t))
	}
	if msg != nil {
		for _, t := range hashtagRegexp.FindAllString(msg.Message, -1) {
			add(t)
		}
	}
	for _, t := range customTags {
		add(t)
	}

	var parts []string
	if len(tags) > 0 {
		parts = append(parts, strings.Join(tags, " "))
	}
	if suffix != "" {
		parts = append(parts, suffix)
	}
	return strings.Join(parts, "\n")
}

// captionEditFunc 返回 tdl EditFunc：把消息文本替换为 buildCaptionHTML 的结果
func captionEditFunc(customTags []string, suffix string) func(msg *tg.Message) (string, []tg.MessageEntityClass, error) {
	return func(msg *tg.Message) (string, []tg.MessageEntityClass, error) {
		captionHTML := buildCaptionHTML(msg, customTags, suffix)
		if captionHTML == "" {
			return "", nil, nil
		}
		var eb entity.Builder
		if err := msghtml.HTML(strings.NewReader(captionHTML), &eb, msghtml.Options{}); err != nil {
			return "", nil, err
		}
		text, entities := eb.Complete()
		return text, entities, nil
	}
}

// sourceLinkHTML 构造可点击的「来源」链接 HTML（不显示 URL）
func sourceLinkHTML(link string) string {
	url := strings.TrimSpace(link)
	switch {
	case strings.HasPrefix(url, "@"):
		url = "https://t.me/" + strings.TrimPrefix(url, "@")
	case !strings.Contains(url, "://"):
		url = "https://" + url
	}
	return `<a href="` + html.EscapeString(url) + `">来源</a>`
}

// botEditFunc Bot 转发 t.me 链接时的 EditFunc：仅保留 #标签+自定义标签+来源。
// direct 模式不改原文；来源开关关闭且无自定义标签时不改原文；
// 来源开关关闭但有自定义标签时只留标签、不加来源。
func (p *MessageProcessor) botEditFunc(link string, customTags []string) func(msg *tg.Message) (string, []tg.MessageEntityClass, error) {
	if p.config.Bot.ForwardMode == "direct" {
		return nil
	}
	suffix := ""
	if p.sourceLinkEnabled() {
		suffix = sourceLinkHTML(link)
	} else if len(customTags) == 0 {
		return nil
	}
	return captionEditFunc(customTags, suffix)
}

// isVideoMessage 判断消息是否为视频（文档带 Video 属性或 video/* MIME）
func isVideoMessage(msg *tg.Message) bool {
	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		return false
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return false
	}
	if strings.HasPrefix(doc.MimeType, "video/") {
		return true
	}
	for _, attr := range doc.Attributes {
		if _, ok := attr.(*tg.DocumentAttributeVideo); ok {
			return true
		}
	}
	return false
}

// forwardFromLink 使用 tdl 的 forward 功能转发消息
// 支持格式:
// - https://t.me/channel/123
// - https://t.me/c/1234567890/123
// - @channel_username
// target: 可选的转发目标 ID，为 nil 时使用配置文件中的默认目标
// single: 是否单条模式，true 只转链接指向的一条，false 合集整组转发
// editFunc: 可选文本编辑回调，nil 表示不改原文
// mediaFilter: 可选媒体过滤，nil 表示不过滤
func (p *MessageProcessor) forwardFromLink(ctx context.Context, link string, target *int64, onProgress func(int, string), single bool, editFunc func(msg *tg.Message) (string, []tg.MessageEntityClass, error), mediaFilter func(msg *tg.Message) bool) error {
	fmt.Printf("✅ 开始转发 (link=%s)\n", link)

	var targetID int64
	if target != nil {
		targetID = *target
	} else {
		targetID = p.config.Bot.ForwardTarget
	}

	var mode forwarder.Mode
	if p.config.Bot.ForwardMode == "direct" {
		mode = forwarder.ModeDirect
	} else {
		mode = forwarder.ModeClone
	}

	opts := forward.Options{
		From:        []string{link},
		To:          fmt.Sprintf("%d", targetID),
		Mode:        mode,
		Single:      single,
		EditFunc:    editFunc,
		MediaFilter: mediaFilter,
		Continue:    true, // 有未完成 checkpoint 时自动续传，不交互询问
		ClearSpoiler: mode == forwarder.ModeClone, // 去除剧透遮罩，direct 模式服务端转发改不了
	}
	if onProgress != nil {
		opts.Progress = &forwardProgress{onProgress: onProgress}
	}

	var kvd storage.Storage
	if p.kv != nil {
		kvd = p.kv
	}
	if err := forward.Run(ctx, p.ext.Client(), kvd, opts); err != nil {
		return fmt.Errorf("转发失败: %w", err)
	}
	fmt.Printf("✅ 转发成功 (link=%s, target=%d)\n", link, targetID)
	return nil
}

// parseJSONMessages 解析导出的 JSON 文件并返回消息链接数组
func (p *MessageProcessor) parseJSONMessages(jsonFilePath string) ([]string, error) {
	// 定义 JSON 结构
	type ExportData struct {
		ID       int64 `json:"id"`
		Messages []struct {
			ID int `json:"id"`
		} `json:"messages"`
	}

	// 读取文件
	data, err := os.ReadFile(jsonFilePath)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}

	// 解析 JSON
	var export ExportData
	if err := json.Unmarshal(data, &export); err != nil {
		return nil, fmt.Errorf("解析 JSON 失败: %w", err)
	}

	// 转换频道 ID（处理负数情况）
	channelID := export.ID
	if channelID < 0 {
		channelID = -channelID - 1000000000000
	}

	// 构造消息链接
	var links []string
	for _, msg := range export.Messages {
		// 构造 t.me 链接
		link := fmt.Sprintf("https://t.me/c/%d/%d", channelID, msg.ID)
		links = append(links, link)
	}

	if len(links) == 0 {
		return nil, fmt.Errorf("未找到任何可转发的消息")
	}

	fmt.Printf("✅ 解析 JSON 完成 (file=%s, channelID=%d, messageCount=%d)\n", jsonFilePath, channelID, len(links))

	return links, nil
}
