package main

import (
	"testing"

	"github.com/gotd/td/tg"
)

// TestCaptionEditFunc Bot t.me 链接克隆的 EditFunc：仅保留 #标签+自定义标签 + 可点击来源
func TestCaptionEditFunc(t *testing.T) {
	cases := []struct {
		name    string
		link    string
		custom  []string
		msgText string
		want    string
		wantURL string
	}{
		{"公开频道原帖", "https://t.me/chan/123", nil, "标题 #jk #短发 正文", "#jk #短发\n来源", "https://t.me/chan/123"},
		{"私有频道", "https://t.me/c/123456/789", nil, "正文 #tag", "#tag\n来源", "https://t.me/c/123456/789"},
		{"@频道", "@somechan", nil, "#tag 正文", "#tag\n来源", "https://t.me/somechan"},
		{"无协议链接", "t.me/chan/123", nil, "#tag", "#tag\n来源", "https://t.me/chan/123"},
		{"自定义标签", "https://t.me/chan/123", []string{"#自定义"}, "正文 #jk", "#jk #自定义\n来源", "https://t.me/chan/123"},
		{"内嵌标签", "https://t.me/chan/123", nil, "正文#内嵌 标签#x#y 结束", "#内嵌 #x #y\n来源", "https://t.me/chan/123"},
		{"无标签只留来源", "https://t.me/chan/123", nil, "没有标签的正文", "来源", "https://t.me/chan/123"},
		{"原文为空只留来源", "https://t.me/chan/123", nil, "", "来源", "https://t.me/chan/123"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			edit := captionEditFunc(c.custom, sourceLinkHTML(c.link))
			text, entities, err := edit(&tg.Message{Message: c.msgText})
			if err != nil {
				t.Fatalf("edit: %v", err)
			}
			if text != c.want {
				t.Errorf("text = %q, want %q", text, c.want)
			}
			if len(entities) != 1 {
				t.Fatalf("entities = %d, want 1: %+v", len(entities), entities)
			}
			u, ok := entities[0].(*tg.MessageEntityTextURL)
			if !ok {
				t.Fatalf("entity type = %T, want *tg.MessageEntityTextURL", entities[0])
			}
			if u.URL != c.wantURL {
				t.Errorf("url = %q, want %q", u.URL, c.wantURL)
			}
			runes := []rune(text)
			if got := string(runes[u.Offset : u.Offset+u.Length]); got != "来源" {
				t.Errorf("entity covers %q, want 来源", got)
			}
		})
	}
}

// TestIsVideoMessage -v 媒体过滤判据
func TestIsVideoMessage(t *testing.T) {
	doc := func(mime string, attrs ...tg.DocumentAttributeClass) *tg.Message {
		return &tg.Message{Media: &tg.MessageMediaDocument{Document: &tg.Document{MimeType: mime, Attributes: attrs}}}
	}
	cases := []struct {
		name string
		msg  *tg.Message
		want bool
	}{
		{"video mime", doc("video/mp4"), true},
		{"video 属性", doc("application/octet-stream", &tg.DocumentAttributeVideo{}), true},
		{"图片文档", doc("image/jpeg"), false},
		{"普通文件", doc("application/zip"), false},
		{"照片媒体", &tg.Message{Media: &tg.MessageMediaPhoto{}}, false},
		{"纯文本", &tg.Message{Message: "hi"}, false},
	}
	for _, c := range cases {
		if got := isVideoMessage(c.msg); got != c.want {
			t.Errorf("%s: isVideoMessage() = %v, want %v", c.name, got, c.want)
		}
	}
}
