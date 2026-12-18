package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/expr-lang/expr"
	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/tg"
	"github.com/iyear/tdl/pkg/texpr"
)

// evalSourceEdit 按 tdl 的实际链路求值：expr 表达式 -> HTML 解析 -> 文本+实体
func evalSourceEdit(t *testing.T, link, msgText string) (string, []tg.MessageEntityClass) {
	t.Helper()
	type env struct {
		Message texpr.EnvMessage
	}
	prog, err := expr.Compile(buildSourceEditExpr(link), expr.Env(env{}), expr.AsKind(reflect.String))
	if err != nil {
		t.Fatalf("compile edit expr: %v", err)
	}
	out, err := expr.Run(prog, env{Message: texpr.EnvMessage{Message: msgText}})
	if err != nil {
		t.Fatalf("run edit expr: %v", err)
	}
	var eb entity.Builder
	if err := html.HTML(strings.NewReader(out.(string)), &eb, html.Options{}); err != nil {
		t.Fatalf("parse html %q: %v", out, err)
	}
	return eb.Complete()
}

func TestBuildSourceEditExpr(t *testing.T) {
	cases := []struct {
		name    string
		link    string
		msgText string
		want    string
		wantURL string
	}{
		{"公开频道原帖", "https://t.me/chan/123", "标题 #jk #短发 正文", "#jk #短发\n来源", "https://t.me/chan/123"},
		{"私有频道", "https://t.me/c/123456/789", "正文 #tag", "#tag\n来源", "https://t.me/c/123456/789"},
		{"@频道", "@somechan", "#tag 正文", "#tag\n来源", "https://t.me/somechan"},
		{"无协议链接", "t.me/chan/123", "#tag", "#tag\n来源", "https://t.me/chan/123"},
		{"内嵌标签", "https://t.me/chan/123", "正文#内嵌 标签#x#y 结束", "#内嵌 #x #y\n来源", "https://t.me/chan/123"},
		{"标签含特殊字符", "https://t.me/chan/123", "#a<b 正文", "#a<b\n来源", "https://t.me/chan/123"},
		{"无标签只留来源", "https://t.me/chan/123", "没有标签的正文", "来源", "https://t.me/chan/123"},
		{"原文为空只留来源", "https://t.me/chan/123", "", "来源", "https://t.me/chan/123"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text, entities := evalSourceEdit(t, c.link, c.msgText)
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
			// 实体应覆盖末尾的「来源」二字（UTF-16 偏移，此处均为 BMP 字符）
			runes := []rune(text)
			if got := string(runes[u.Offset : u.Offset+u.Length]); got != "来源" {
				t.Errorf("entity covers %q, want 来源", got)
			}
		})
	}
}
