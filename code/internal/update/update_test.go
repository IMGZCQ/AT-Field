package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"0.2.26", "0.2.25", true},
		{"v0.2.26", "0.2.25", true},
		{"0.2.25", "0.2.25", false},
		{"0.2.24", "0.2.25", false},
		{"0.2.100", "0.2.99", true},
		{"0.3", "0.2.99", true},
		{"1.0.0", "0.9.9", true},
		{"0.2.25", "0.2.25-beta.1", true},
		{"0.2.25-beta.2", "0.2.25-beta.1", true},
		{"0.2.25-beta.2", "0.2.25-beta.10", false},
		{"0.2.25-rc.1", "0.2.25-beta.9", true},
		{"0.2.25", "dev", false},
		{"dev", "0.2.25", false},
		{"", "0.2.25", false},
		{"0.2.26", "", false},
	}
	for _, c := range cases {
		if got := Newer(c.latest, c.current); got != c.want {
			t.Errorf("Newer(%q, %q) = %v，期望 %v", c.latest, c.current, got, c.want)
		}
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"0.2.25":    "0.2.25",
		" v0.2.25 ": "0.2.25",
		"V1.2.3-rc": "1.2.3-rc",
	}
	for raw, want := range cases {
		got, ok := Normalize(raw)
		if !ok || got != want {
			t.Errorf("Normalize(%q) = (%q, %v)，期望 (%q, true)", raw, got, ok, want)
		}
	}
	for _, bad := range []string{"", "dev", "v", "1.2.x", "1..2"} {
		if got, ok := Normalize(bad); ok {
			t.Errorf("Normalize(%q) 应判定为非法，却得到 %q", bad, got)
		}
	}
}

func TestParseFndepot(t *testing.T) {
	body := []byte(`{
		"apps": {
			"fndesk": {"releases": {"9.9.9": {}}},
			"AT-ForceField": {"releases": {
				"0.2.20": {"packages": {}},
				"0.2.26": {"packages": {}},
				"0.2.9": {"packages": {}},
				"notes": {}
			}}
		}
	}`)
	got, err := parseFndepot(body)
	if err != nil || got != "0.2.26" {
		t.Fatalf("parseFndepot = (%q, %v)，期望 (0.2.26, nil)", got, err)
	}

	if _, err := parseFndepot([]byte(`{"apps":{}}`)); err == nil {
		t.Error("缺少 AT-ForceField 时应报错")
	}
	if _, err := parseFndepot([]byte(`{"apps":{"AT-ForceField":{"releases":{}}}}`)); err == nil {
		t.Error("没有任何发布记录时应报错")
	}
	if _, err := parseFndepot([]byte(`not json`)); err == nil {
		t.Error("非法 JSON 应报错")
	}
}

func TestParseGitHub(t *testing.T) {
	got, err := parseGitHub([]byte(`{"tag_name":"v0.2.25","draft":false,"prerelease":false}`))
	if err != nil || got != "0.2.25" {
		t.Fatalf("parseGitHub = (%q, %v)，期望 (0.2.25, nil)", got, err)
	}
	if _, err := parseGitHub([]byte(`{"tag_name":"v0.2.25","draft":false,"prerelease":true}`)); err == nil {
		t.Error("预发布版不应作为更新提示")
	}
	if _, err := parseGitHub([]byte(`{"tag_name":"nightly"}`)); err == nil {
		t.Error("非法标签应报错")
	}
}

// 首选源失败时自动回退 GitHub；首选源正常时不访问 GitHub
func TestLatestFallback(t *testing.T) {
	githubHit := 0
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		githubHit++
		if r.Header.Get("User-Agent") == "" {
			t.Error("请求 GitHub 时必须带 User-Agent")
		}
		w.Write([]byte(`{"tag_name":"v0.2.30","draft":false,"prerelease":false}`))
	}))
	defer gh.Close()

	fnOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"apps":{"AT-ForceField":{"releases":{"0.2.26":{}}}}}`))
	}))
	defer fnOK.Close()

	fnDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer fnDown.Close()

	origFn, origGh := fndepotURL, githubReleasesURL
	defer func() { fndepotURL, githubReleasesURL = origFn, origGh }()
	githubReleasesURL = gh.URL

	// 首选源可用
	fndepotURL = fnOK.URL
	v, src, err := Latest(context.Background())
	if err != nil || v != "0.2.26" || src != "fndepot" {
		t.Fatalf("首选源正常时 = (%q, %q, %v)", v, src, err)
	}
	if githubHit != 0 {
		t.Errorf("首选源正常时不应访问 GitHub，实际访问 %d 次", githubHit)
	}

	// 首选源异常 → 回退 GitHub
	fndepotURL = fnDown.URL
	v, src, err = Latest(context.Background())
	if err != nil || v != "0.2.30" || src != "github" {
		t.Fatalf("首选源失败时应回退 GitHub，得到 (%q, %q, %v)", v, src, err)
	}
	if githubHit != 1 {
		t.Errorf("应访问 GitHub 1 次，实际 %d 次", githubHit)
	}

	// 两个源都失败
	githubReleasesURL = fnDown.URL
	_, _, err = Latest(context.Background())
	if err == nil || !strings.Contains(err.Error(), "fndepot") || !strings.Contains(err.Error(), "github") {
		t.Errorf("两个源都失败时应返回合并错误，得到 %v", err)
	}
}

func TestCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"apps":{"AT-ForceField":{"releases":{"0.2.26":{}}}}}`))
	}))
	defer srv.Close()
	orig := fndepotURL
	defer func() { fndepotURL = orig }()
	fndepotURL = srv.URL

	res, err := Check(context.Background(), "0.2.25")
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if !res.HasUpdate || res.Latest != "0.2.26" || res.Current != "0.2.25" || res.Source != "fndepot" || res.ReleaseURL == "" {
		t.Errorf("Check 结果不符合预期: %+v", res)
	}

	res, err = Check(context.Background(), "0.2.26")
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.HasUpdate {
		t.Errorf("版本相同时不应提示更新: %+v", res)
	}
}
