// Package update 检测飞牛AT力场是否有新版本：只读取远端版本号并做比较，
// 不下载安装包，也不执行任何更新操作。
package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// ReleasePageURL 新版本说明 / 下载页，只交给用户自己打开
	ReleasePageURL = "https://github.com/IMGZCQ/AT-Field/releases/latest"

	appKey = "AT-ForceField"
)

// Result 一次版本检测的结果，直接作为接口返回值
type Result struct {
	Current    string `json:"current"`
	Latest     string `json:"latest"`
	HasUpdate  bool   `json:"hasUpdate"`
	Source     string `json:"source"`     // fndepot / github
	ReleaseURL string `json:"releaseUrl"` // 新版本说明页
}

var (
	// fndepotURL 首选版本源：米恋泥应用源索引（JSON），应用以 AT-ForceField 为键
	fndepotURL = "https://fndepot.imcq.top/"
	// githubReleasesURL 备用版本源：GitHub Releases 最新正式版
	githubReleasesURL = "https://api.github.com/repos/IMGZCQ/AT-Field/releases/latest"

	client = &http.Client{Timeout: 8 * time.Second}
)

// Check 依次查询首选源与备用源，返回与 current 比较后的结果。
func Check(ctx context.Context, current string) (Result, error) {
	latest, source, err := Latest(ctx)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Current:    current,
		Latest:     latest,
		HasUpdate:  Newer(latest, current),
		Source:     source,
		ReleaseURL: ReleasePageURL,
	}, nil
}

// Latest 先查 fndepot 应用源，失败再查 GitHub Releases；两者都失败时返回合并后的错误。
func Latest(ctx context.Context) (version, source string, err error) {
	v, fnErr := fromFndepot(ctx)
	if fnErr == nil {
		return v, "fndepot", nil
	}
	if v, e := fromGitHub(ctx); e == nil {
		return v, "github", nil
	} else {
		return "", "", fmt.Errorf("fndepot: %v; github: %w", fnErr, e)
	}
}

func fromFndepot(ctx context.Context) (string, error) {
	body, err := get(ctx, fndepotURL, "application/json")
	if err != nil {
		return "", err
	}
	return parseFndepot(body)
}

// parseFndepot 从应用源索引中取出 AT-ForceField 的所有发布版本号，选其中最高的一个。
// 结构：{"apps":{"AT-ForceField":{"releases":{"0.2.25":{...}}}}}
func parseFndepot(body []byte) (string, error) {
	var idx struct {
		Apps map[string]struct {
			Releases map[string]json.RawMessage `json:"releases"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(body, &idx); err != nil {
		return "", fmt.Errorf("解析应用源失败: %w", err)
	}
	app, ok := idx.Apps[appKey]
	if !ok || len(app.Releases) == 0 {
		return "", fmt.Errorf("应用源中没有 %s 的发布记录", appKey)
	}
	best := ""
	for raw := range app.Releases {
		v, ok := Normalize(raw)
		if !ok {
			continue
		}
		if best == "" || Newer(v, best) {
			best = v
		}
	}
	if best == "" {
		return "", fmt.Errorf("应用源中没有可识别的版本号")
	}
	return best, nil
}

func fromGitHub(ctx context.Context) (string, error) {
	body, err := get(ctx, githubReleasesURL, "application/vnd.github+json")
	if err != nil {
		return "", err
	}
	return parseGitHub(body)
}

// parseGitHub 解析 releases/latest 返回的单个发布对象，取 tag_name（如 v0.2.25）。
func parseGitHub(body []byte) (string, error) {
	var rel struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return "", fmt.Errorf("解析 GitHub 发布信息失败: %w", err)
	}
	if rel.Draft || rel.Prerelease {
		return "", fmt.Errorf("GitHub 最新发布不是正式版")
	}
	v, ok := Normalize(rel.TagName)
	if !ok {
		return "", fmt.Errorf("GitHub 发布标签 %q 不是有效版本号", rel.TagName)
	}
	return v, nil
}

func get(ctx context.Context, url, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// GitHub API 强制要求 User-Agent
	req.Header.Set("User-Agent", "AT-ForceField")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// 索引与发布信息都不大，限制读取上限，避免异常响应拖垮内存
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// Newer 判断 latest 是否比 current 更新。任一版本号无法识别（如开发版的 dev）时返回 false。
func Newer(latest, current string) bool {
	lv, ok1 := parseVersion(latest)
	cv, ok2 := parseVersion(current)
	return ok1 && ok2 && compare(lv, cv) > 0
}

// Normalize 去掉空白与可选的前导 v，校验是否为合法版本号并返回规范化写法。
func Normalize(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		s = s[1:]
	}
	if _, ok := parseVersion(s); !ok {
		return "", false
	}
	return s, true
}

// version 形如 0.2.25 / 0.2.26-beta.1，比较规则对齐 SemVer：
// 数字段逐位比较，同号时正式版高于预发布版，预发布标识中数字低于字母。
type version struct {
	nums []int
	pre  []string
}

func parseVersion(raw string) (version, bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		s = s[1:]
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i] // 忽略构建元数据
	}
	var pre []string
	if i := strings.IndexByte(s, '-'); i >= 0 {
		if p := s[i+1:]; p != "" {
			pre = strings.Split(p, ".")
		}
		s = s[:i]
	}
	if s == "" {
		return version{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 4 {
		return version{}, false
	}
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return version{}, false
		}
		nums = append(nums, n)
	}
	return version{nums: nums, pre: pre}, true
}

func compare(a, b version) int {
	n := len(a.nums)
	if len(b.nums) > n {
		n = len(b.nums)
	}
	for i := 0; i < n; i++ {
		av, bv := 0, 0
		if i < len(a.nums) {
			av = a.nums[i]
		}
		if i < len(b.nums) {
			bv = b.nums[i]
		}
		if av != bv {
			if av < bv {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a.pre) == 0 && len(b.pre) == 0:
		return 0
	case len(a.pre) == 0:
		return 1
	case len(b.pre) == 0:
		return -1
	}
	for i := 0; i < len(a.pre) && i < len(b.pre); i++ {
		if c := comparePre(a.pre[i], b.pre[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(a.pre) < len(b.pre):
		return -1
	case len(a.pre) > len(b.pre):
		return 1
	}
	return 0
}

func comparePre(x, y string) int {
	xn, xerr := strconv.Atoi(x)
	yn, yerr := strconv.Atoi(y)
	switch {
	case xerr == nil && yerr == nil:
		if xn < yn {
			return -1
		}
		if xn > yn {
			return 1
		}
		return 0
	case xerr == nil:
		return -1
	case yerr == nil:
		return 1
	default:
		return strings.Compare(x, y)
	}
}
