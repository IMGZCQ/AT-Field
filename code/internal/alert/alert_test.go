package alert

import (
	"strings"
	"testing"

	"atforcefield/internal/store"
)

// ValidateHook 是防止 SSRF / 误填的唯一入口：只放行 https + 三个厂商官方域名
func TestValidateHook(t *testing.T) {
	ok := []string{
		"",
		"   ",
		"https://open.feishu.cn/open-apis/bot/v2/hook/abc-123",
		"https://open.larksuite.com/open-apis/bot/v2/hook/abc",
		"https://open.larkoffice.com/open-apis/bot/v2/hook/abc",
		"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=1",
		"https://oapi.dingtalk.com/robot/send?access_token=1",
	}
	for _, h := range ok {
		if err := ValidateHook(h); err != nil {
			t.Errorf("ValidateHook(%q) 应通过，实际报错：%v", h, err)
		}
	}
	bad := []string{
		"not-a-url",
		"open.feishu.cn/open-apis/bot/v2/hook/abc",    // 缺 scheme
		"http://open.feishu.cn/open-apis/bot/v2/hook", // 非 https
		"https://evil.example.com/hook",
		"https://127.0.0.1/hook",
		"https://192.168.1.10/hook",
		"https://open.feishu.cn.evil.com/hook", // 后缀伪装
	}
	for _, h := range bad {
		if err := ValidateHook(h); err == nil {
			t.Errorf("ValidateHook(%q) 应被拒绝，实际通过", h)
		}
	}
}

// 常见厂商错误码要翻译成可操作的提示，并保留原始 code/msg
func TestPushErrorHints(t *testing.T) {
	cases := []struct {
		hook string
		code int
		want string
	}{
		{"https://open.feishu.cn/open-apis/bot/v2/hook/x", 19021, "签名校验失败"},
		{"https://oapi.dingtalk.com/robot/send?access_token=x", 310000, "加签校验失败"},
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=x", 93000, "Webhook 无效"},
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=x", 45009, "推送频率超限"},
	}
	for _, c := range cases {
		err := pushError(c.hook, c.code, "boom")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("pushError(%d) 应包含 %q，实际：%v", c.code, c.want, err)
		}
		if err != nil && !strings.Contains(err.Error(), "boom") {
			t.Errorf("pushError(%d) 应保留原始信息，实际：%v", c.code, err)
		}
	}
	// 未知错误码保留原始 code 与 msg
	err := pushError("https://open.feishu.cn/x", 12345, "boom")
	if err == nil || !strings.Contains(err.Error(), "12345") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("未知错误码应原样返回，实际：%v", err)
	}
}

// hooksOf 按飞书 → 企业微信 → 钉钉的顺序收集，飞书留空时回退环境变量
func TestHooksOf(t *testing.T) {
	a := store.AlertConfig{
		Webhook:      "https://open.feishu.cn/a",
		WecomWebhook: "https://qyapi.weixin.qq.com/b",
		DingWebhook:  "https://oapi.dingtalk.com/c",
	}
	if got := hooksOf(a); len(got) != 3 {
		t.Errorf("三个渠道都应收集，实际 %v", got)
	}
	t.Setenv("ATFF_ALERT_WEBHOOK", "https://open.larksuite.com/env")
	got := hooksOf(store.AlertConfig{})
	if len(got) != 1 || got[0] != "https://open.larksuite.com/env" {
		t.Errorf("飞书未填时应回退环境变量，实际 %v", got)
	}
}
