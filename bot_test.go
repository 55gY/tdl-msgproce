// tdl-msgproce - Bot 相关单元测试
package main

import (
	"errors"
	"reflect"
	"testing"
)

// TestShortNetErr 网络错误 -> 简短中文原因映射
func TestShortNetErr(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`Post "http://x/api": dial tcp: i/o timeout`, "连接超时"},
		{`Post "http://x/api": context deadline exceeded`, "连接超时"},
		{`Post "http://x/api": dial tcp: connection refused`, "连接被拒绝"},
		{`Post "http://x/api": no such host`, "域名解析失败"},
		{`Post "https://x/api": tls: handshake failure`, "TLS 握手失败"},
		{`Post "https://x/api": x509: certificate signed by unknown authority`, "TLS 握手失败"},
		{`Post "http://x/api": something unexpected`, "网络异常"},
	}
	for _, c := range cases {
		if got := shortNetErr(errors.New(c.in)); got != c.want {
			t.Errorf("shortNetErr(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestExtractTelegramLinkTasks -a/-v/自定义标签逐条解析
func TestExtractTelegramLinkTasks(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []botLinkTask
	}{
		{"单条无标记", "https://t.me/a/11", []botLinkTask{{Link: "https://t.me/a/11"}}},
		{"合集全部", "https://t.me/a/11 -a", []botLinkTask{{Link: "https://t.me/a/11", Album: true}}},
		{"仅合集视频", "https://t.me/a/11 -v", []botLinkTask{{Link: "https://t.me/a/11", VideoOnly: true}}},
		{"自定义标签", "t.me/a/11 -a #自定义标签", []botLinkTask{{Link: "t.me/a/11", Album: true, Tags: []string{"#自定义标签"}}}},
		{"多行混合", "t.me/a/11 -a\nt.me/b/11 -v\nt.me/c/11", []botLinkTask{{Link: "t.me/a/11", Album: true}, {Link: "t.me/b/11", VideoOnly: true}, {Link: "t.me/c/11"}}},
		{"同行标记只跟前一条", "t.me/a/11 -a t.me/b/22", []botLinkTask{{Link: "t.me/a/11", Album: true}, {Link: "t.me/b/22"}}},
		{"同行标签共享", "t.me/a/11 t.me/b/22 #共享", []botLinkTask{{Link: "t.me/a/11", Tags: []string{"#共享"}}, {Link: "t.me/b/22", Tags: []string{"#共享"}}}},
		{"标记在链接前不认", "-a t.me/a/11", []botLinkTask{{Link: "t.me/a/11"}}},
		{"标签在链接前不认", "#前置 t.me/a/11", []botLinkTask{{Link: "t.me/a/11"}}},
		{"标记单独一行不认", "t.me/a/11\n-a", []botLinkTask{{Link: "t.me/a/11"}}},
		{"粘连不认", "t.me/a/11-a", []botLinkTask{{Link: "t.me/a/11-a"}}},
		{"@频道带标记", "@somechan -a", []botLinkTask{{Link: "@somechan", Album: true}}},
		{"无链接", "hello -a world", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := extractTelegramLinkTasks(c.text)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestUniqueBotLinkTasks 同链接去重时 -a/-v 取并集、标签合并
func TestUniqueBotLinkTasks(t *testing.T) {
	got := uniqueBotLinkTasks([]botLinkTask{
		{Link: "t.me/a/11"},
		{Link: "t.me/b/22", Tags: []string{"#x"}},
		{Link: "t.me/a/11", Album: true},
		{Link: "t.me/b/22", VideoOnly: true, Tags: []string{"#x", "#y"}},
	})
	want := []botLinkTask{
		{Link: "t.me/a/11", Album: true},
		{Link: "t.me/b/22", VideoOnly: true, Tags: []string{"#x", "#y"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestTaskStatusLine(t *testing.T) {
	cases := []struct {
		task *ForwardTask
		want string
	}{
		{&ForwardTask{ID: 1}, "⏳  #1 [待处理] <a href=\"https://t.me/a/1\">来源</a>\n"},
		{&ForwardTask{ID: 2, Album: true}, "⏳  #2 （集合）[待处理] <a href=\"https://t.me/a/1\">来源</a>\n"},
		{&ForwardTask{ID: 3, VideoOnly: true}, "⏳  #3 （集合-仅视频）[待处理] <a href=\"https://t.me/a/1\">来源</a>\n"},
	}
	for _, c := range cases {
		if got := taskStatusLine("⏳", c.task, "待处理", "https://t.me/a/1"); got != c.want {
			t.Errorf("taskStatusLine(%+v) = %q, want %q", c.task, got, c.want)
		}
	}
}
