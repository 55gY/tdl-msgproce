package forwarder

import (
	"strings"
	"testing"

	"github.com/gotd/td/tg"
)

// tagsOnly 模拟上层 EditFunc：只保留 #标签
func tagsOnly(msg *tg.Message) (string, []tg.MessageEntityClass, error) {
	var tags []string
	for _, w := range strings.Fields(msg.Message) {
		if strings.HasPrefix(w, "#") {
			tags = append(tags, w)
		}
	}
	return strings.Join(tags, " "), nil, nil
}

func TestApplyCaptionEdit(t *testing.T) {
	// caption 挂在第一张图，链接指向第二条视频
	grouped := []*tg.Message{
		{ID: 1, Message: "正文 #jk #短发"},
		{ID: 2},
		{ID: 3},
	}
	if err := applyCaptionEdit(grouped, 2, tagsOnly); err != nil {
		t.Fatal(err)
	}
	if grouped[0].Message != "#jk #短发" {
		t.Errorf("carrier caption = %q, want #jk #短发", grouped[0].Message)
	}
	if grouped[1].Message != "" || grouped[2].Message != "" {
		t.Errorf("other members not cleared: %q %q", grouped[1].Message, grouped[2].Message)
	}

	// 无 caption 载体：结果挂链接成员
	grouped = []*tg.Message{{ID: 1}, {ID: 2}, {ID: 3}}
	if err := applyCaptionEdit(grouped, 2, func(msg *tg.Message) (string, []tg.MessageEntityClass, error) {
		return "#自定义\n来源", nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if grouped[1].Message != "#自定义\n来源" {
		t.Errorf("elem caption = %q", grouped[1].Message)
	}
}

func TestTransferCaption(t *testing.T) {
	// -v 筛掉 caption 载体（图片），caption 转移到保留的视频
	grouped := []*tg.Message{
		{ID: 1, Message: "#jk #短发"},
		{ID: 2},
	}
	kept := []*tg.Message{grouped[1]}
	transferCaption(kept, grouped)
	if kept[0].Message != "#jk #短发" {
		t.Errorf("transferred caption = %q", kept[0].Message)
	}

	// 保留成员已有 caption 时不覆盖
	grouped = []*tg.Message{{ID: 1, Message: "#a"}, {ID: 2, Message: "#b"}}
	kept = []*tg.Message{grouped[1]}
	transferCaption(kept, grouped)
	if kept[0].Message != "#b" {
		t.Errorf("caption overwritten: %q", kept[0].Message)
	}
}
