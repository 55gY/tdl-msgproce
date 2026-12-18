// tdl-msgproce - Bot 相关单元测试
package main

import (
	"errors"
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

// TestExtractTelegramLinkTasks -a 合集标记逐条解析
func TestExtractTelegramLinkTasks(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []botLinkTask
	}{
		{"单条无标记", "https://t.me/a/11", []botLinkTask{{"https://t.me/a/11", false}}},
		{"单条带标记", "https://t.me/a/11 -a", []botLinkTask{{"https://t.me/a/11", true}}},
		{"多行混合", "t.me/a/11 -a\nt.me/b/11", []botLinkTask{{"t.me/a/11", true}, {"t.me/b/11", false}}},
		{"同行多链接标记只跟前一条", "t.me/a/11 -a t.me/b/22", []botLinkTask{{"t.me/a/11", true}, {"t.me/b/22", false}}},
		{"标记在链接前不认", "-a t.me/a/11", []botLinkTask{{"t.me/a/11", false}}},
		{"标记单独一行不认", "t.me/a/11\n-a", []botLinkTask{{"t.me/a/11", false}}},
		{"粘连不认", "t.me/a/11-a", []botLinkTask{{"t.me/a/11-a", false}}},
		{"@频道带标记", "@somechan -a", []botLinkTask{{"@somechan", true}}},
		{"无链接", "hello -a world", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := extractTelegramLinkTasks(c.text)
			if len(got) != len(c.want) {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("[%d] got %+v, want %+v", i, got[i], c.want[i])
				}
			}
		})
	}
}

// TestUniqueBotLinkTasks 同链接去重时合集胜出
func TestUniqueBotLinkTasks(t *testing.T) {
	got := uniqueBotLinkTasks([]botLinkTask{
		{"t.me/a/11", false},
		{"t.me/b/22", false},
		{"t.me/a/11", true},
		{"t.me/b/22", false},
	})
	want := []botLinkTask{{"t.me/a/11", true}, {"t.me/b/22", false}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("[%d] got %+v, want %+v", i, got[i], want[i])
		}
	}
}
