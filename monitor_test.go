// tdl-msgproce - 监听/克隆相关单元测试
package main

import (
	"testing"

	"github.com/gotd/td/tg"
)

// TestBuildSourceSuffix 来源后缀构造：频道链接/用户/群组/隐藏来源
func TestBuildSourceSuffix(t *testing.T) {
	cases := []struct {
		name string
		fwd  tg.MessageFwdHeader
		ent  tg.Entities
		want string
	}{
		{
			name: "公开频道带原帖",
			fwd:  tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: 111}, ChannelPost: 42},
			ent:  tg.Entities{Channels: map[int64]*tg.Channel{111: {ID: 111, Username: "somechan", Title: "某频道"}}},
			want: `<a href="https://t.me/somechan/42">来源</a>`,
		},
		{
			name: "公开频道无原帖ID",
			fwd:  tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: 111}},
			ent:  tg.Entities{Channels: map[int64]*tg.Channel{111: {ID: 111, Username: "somechan"}}},
			want: `<a href="https://t.me/somechan">来源</a>`,
		},
		{
			name: "私有频道内部链接",
			fwd:  tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: 222}, ChannelPost: 7},
			ent:  tg.Entities{Channels: map[int64]*tg.Channel{222: {ID: 222, Title: "私有频道"}}},
			want: `<a href="https://t.me/c/222/7">来源</a>`,
		},
		{
			name: "频道不在entities里兜底",
			fwd:  tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: 333}, ChannelPost: 9},
			ent:  tg.Entities{},
			want: `<a href="https://t.me/c/333/9">来源</a>`,
		},
		{
			name: "用户带username",
			fwd:  tg.MessageFwdHeader{FromID: &tg.PeerUser{UserID: 444}},
			ent:  tg.Entities{Users: map[int64]*tg.User{444: {ID: 444, Username: "someuser"}}},
			want: `<a href="https://t.me/someuser">来源</a>`,
		},
		{
			name: "用户无username显示名字并转义",
			fwd:  tg.MessageFwdHeader{FromID: &tg.PeerUser{UserID: 555}},
			ent:  tg.Entities{Users: map[int64]*tg.User{555: {ID: 555, FirstName: "A<B", LastName: "C&D"}}},
			want: "来源：A&lt;B C&amp;D",
		},
		{
			name: "群组显示群名",
			fwd:  tg.MessageFwdHeader{FromID: &tg.PeerChat{ChatID: 666}},
			ent:  tg.Entities{Chats: map[int64]*tg.Chat{666: {ID: 666, Title: "某群"}}},
			want: "来源：某群",
		},
		{
			name: "隐藏来源只有名字",
			fwd:  tg.MessageFwdHeader{FromName: "Hidden Name"},
			ent:  tg.Entities{},
			want: "来源：Hidden Name",
		},
		{
			name: "无来源信息",
			fwd:  tg.MessageFwdHeader{},
			ent:  tg.Entities{},
			want: "",
		},
	}
	for _, c := range cases {
		if got := buildSourceSuffix(c.fwd, c.ent); got != c.want {
			t.Errorf("%s: buildSourceSuffix() = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestBuildCloneCaption 克隆文本构造：#标签 + 可选后缀
func TestBuildCloneCaption(t *testing.T) {
	suffix := `<a href="https://t.me/somechan/42">来源</a>`
	cases := []struct {
		name   string
		msg    *tg.Message
		suffix string
		want   string
	}{
		{"标签加来源", &tg.Message{Message: "正文 #jk #短发 其他"}, suffix, "#jk #短发\n" + suffix},
		{"无标签只有来源", &tg.Message{Message: "没有标签的正文"}, suffix, suffix},
		{"只有标签", &tg.Message{Message: "#a 正文"}, "", "#a"},
		{"无标签无后缀", &tg.Message{Message: "正文"}, "", ""},
		{"msg为空只有后缀", nil, suffix, suffix},
		{"标签含特殊字符转义", &tg.Message{Message: "#a&b 正文"}, "", "#a&amp;b"},
	}
	for _, c := range cases {
		if got := buildCloneCaption(c.msg, c.suffix); got != c.want {
			t.Errorf("%s: buildCloneCaption() = %q, want %q", c.name, got, c.want)
		}
	}
}
