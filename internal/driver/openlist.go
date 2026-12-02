package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrUnsupportedDriver 不支持的驱动类型
	ErrUnsupportedDriver = errors.New("不支持的驱动类型，目前仅支持 openlist")
	// ErrNotFound 路径不存在
	ErrNotFound = errors.New("路径不存在")
)

// OpenList OpenList/AList 驱动
type OpenList struct {
	base    string
	token   string
	client  *http.Client
	limiter *rateLimiter // 按 base 共享的 API 限速器（115 限流）
}

// NewOpenList 创建 OpenList 驱动
func NewOpenList(base, token string) *OpenList {
	return &OpenList{
		base:    stringsTrimSuffix(base),
		token:   token,
		client:  &http.Client{Timeout: 30 * time.Second},
		limiter: getLimiter(stringsTrimSuffix(base)),
	}
}

func stringsTrimSuffix(s string) string {
	for len(s) > 1 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// apiResp OpenList API 通用响应
type apiResp struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type fileData struct {
	Name     string `json:"name"`
	Size     *int64 `json:"size"`
	IsDir    *bool  `json:"is_dir"`
	Modified string `json:"modified"`
}

func (d fileData) file() (File, error) {
	if d.Name == "" || d.IsDir == nil {
		return File{}, fmt.Errorf("OpenList 对象缺少 name 或 is_dir")
	}
	f := File{Name: d.Name, Size: -1, IsDir: *d.IsDir, Modified: parseOpenListTime(d.Modified)}
	if d.Size != nil {
		f.Size = *d.Size
	}
	return f, nil
}

// OpenList paginates list responses (100 entries per page). The same bound
// also covers metadata and write acknowledgements from the upstream API.
const maxOpenListResponseBytes = 4 << 20

type openListAPIError struct {
	endpoint string
	code     int
	message  string
}

func (e *openListAPIError) Error() string {
	const maxMessageRunes = 256
	message := []rune(e.message)
	if len(message) > maxMessageRunes {
		return fmt.Sprintf("OpenList %s: code=%d message=%q…", e.endpoint, e.code, string(message[:maxMessageRunes]))
	}
	return fmt.Sprintf("OpenList %s: code=%d message=%q", e.endpoint, e.code, e.message)
}

// parseOpenListTime 兼容解析 OpenList 返回的时间格式：
// 新版：RFC3339 纳秒（"2026-01-29T16:27:26.947903156+08:00"）
// 旧版：无时区（"2006-01-02 15:04:05"）、纯日期、unix 秒等
// 解析失败返回零值
func parseOpenListTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	// 带时区格式
	for _, l := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(l, s); err == nil {
			return t
		}
	}
	// 无时区格式按本地时区解析
	for _, l := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t
		}
	}
	// unix 秒/毫秒
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 {
			n /= 1000 // 毫秒
		}
		return time.Unix(n, 0)
	}
	return time.Time{}
}

// post 向 OpenList API 发 POST 请求（经限速器排队，防触发远端限流）
func (o *OpenList) post(ctx context.Context, api string, payload any) (apiResp, error) {
	if err := o.limiter.wait(ctx); err != nil {
		return apiResp{}, err
	}
	var resp apiResp
	body, err := json.Marshal(payload)
	if err != nil {
		return resp, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.base+api, bytes.NewReader(body))
	if err != nil {
		return resp, err
	}
	req.Header.Set("Content-Type", "application/json")
	if o.token != "" {
		req.Header.Set("Authorization", o.token)
	}
	r, err := o.client.Do(req)
	if err != nil {
		return resp, err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return resp, fmt.Errorf("OpenList HTTP %d", r.StatusCode)
	}
	if r.ContentLength > maxOpenListResponseBytes {
		return resp, fmt.Errorf("OpenList %s: 响应体超过 %d 字节", api, maxOpenListResponseBytes)
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxOpenListResponseBytes+1))
	if err != nil {
		return resp, err
	}
	if len(data) > maxOpenListResponseBytes {
		return resp, fmt.Errorf("OpenList %s: 响应体超过 %d 字节", api, maxOpenListResponseBytes)
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return resp, fmt.Errorf("OpenList %s: 响应解析失败: %w", api, err)
	}
	if resp.Code != 200 {
		return resp, &openListAPIError{endpoint: api, code: resp.Code, message: resp.Message}
	}
	return resp, nil
}

// listPerPage 单页条数（OpenList 文档 per_page 上限为 100）
const listPerPage = 100

// List 列出目录内容，处理分页
func (o *OpenList) List(ctx context.Context, path string) ([]File, error) {
	return o.list(ctx, path, false)
}

// ListRefresh 强制刷新列出目录内容（refresh=true 绕过 OpenList/AList 缓存）
func (o *OpenList) ListRefresh(ctx context.Context, path string) ([]File, error) {
	return o.list(ctx, path, true)
}

// list 列出目录内容（refresh=true 时要求上游强制刷新）
func (o *OpenList) list(ctx context.Context, path string, refresh bool) ([]File, error) {
	var files []File
	seen := map[string]bool{}
	var expectedTotal *int64
	page := 1
	for {
		resp, err := o.post(ctx, "/api/fs/list", map[string]any{
			"path":     path,
			"password": "",
			"page":     page,
			"per_page": listPerPage,
			"refresh":  refresh,
		})
		if err != nil {
			return nil, err
		}
		if string(resp.Data) == "null" || len(resp.Data) == 0 {
			return nil, ErrNotFound
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(resp.Data, &fields); err != nil {
			return nil, err
		}
		content, hasContent := fields["content"]
		if !hasContent {
			return nil, fmt.Errorf("OpenList list 缺少 content")
		}
		var total *int64
		if raw, ok := fields["total"]; ok {
			if err := json.Unmarshal(raw, &total); err != nil || total == nil || *total < 0 {
				return nil, fmt.Errorf("OpenList list total 无效")
			}
		}
		if string(content) == "null" && (total == nil || *total != 0) {
			return nil, fmt.Errorf("OpenList list 空 content 缺少有效 total")
		}
		if total != nil {
			if expectedTotal != nil && *expectedTotal != *total {
				return nil, fmt.Errorf("OpenList list total 在分页期间变化")
			}
			expectedTotal = total
		} else if expectedTotal != nil {
			return nil, fmt.Errorf("OpenList list 分页缺少 total")
		}
		var entries []fileData
		if err := json.Unmarshal(content, &entries); err != nil {
			return nil, err
		}
		for _, entry := range entries {
			f, err := entry.file()
			if err != nil {
				return nil, err
			}
			if seen[f.Name] {
				return nil, fmt.Errorf("OpenList list 名称分页重复")
			}
			seen[f.Name] = true
			files = append(files, f)
		}
		if total != nil && int64(len(files)) > *total {
			return nil, fmt.Errorf("OpenList list 超出 total")
		}
		if total != nil && int64(len(files)) < *total && len(entries) == 0 {
			return nil, fmt.Errorf("OpenList list 分页不完整")
		}
		// 服务端返回 total 时用它判断是否还有下一页，避免恰好整页时的多余空请求
		if total != nil && int64(len(files)) >= *total {
			break
		}
		if total == nil && len(entries) < listPerPage {
			break
		}
		page++
	}
	return files, nil
}

// Stat queries a single OpenList object. A proxy 404, malformed/empty data,
// or a generic upstream failure is not proof that the object is absent.
func (o *OpenList) Stat(ctx context.Context, path string) (File, error) {
	resp, err := o.post(ctx, "/api/fs/get", map[string]string{"path": path, "password": ""})
	if err != nil {
		if apiErr, ok := errors.AsType[*openListAPIError](err); ok {
			message := strings.ToLower(strings.TrimSpace(apiErr.message))
			objectMissing := message == "object not found" || strings.HasSuffix(message, ": object not found")
			if (apiErr.code == 404 || apiErr.code == 500) && objectMissing {
				return File{}, ErrNotFound
			}
		}
		return File{}, err
	}
	var entry fileData
	if err := json.Unmarshal(resp.Data, &entry); err != nil {
		return File{}, fmt.Errorf("OpenList get 响应解析失败: %w", err)
	}
	f, err := entry.file()
	if err != nil {
		return File{}, err
	}
	if _, name := SplitPath(path); name != "" && f.Name != name {
		return File{}, fmt.Errorf("OpenList get 返回的对象名称与请求不符")
	}
	return f, nil
}

// Remove 删除路径（文件或目录）
// OpenList 的 /api/fs/remove 要求请求体为 {"dir": 父目录, "names": [名称]}，
// 不是 AList 旧版的路径数组；传错格式会报 "Empty file names"
func (o *OpenList) Remove(ctx context.Context, path string) error {
	dir, name := SplitPath(path)
	_, err := o.post(ctx, "/api/fs/remove", map[string]any{"dir": dir, "names": []string{name}})
	return err
}

// Rename 重命名
func (o *OpenList) Rename(ctx context.Context, path, newName string) error {
	_, err := o.post(ctx, "/api/fs/rename", map[string]any{"path": path, "name": newName})
	return err
}

// Mkdir 创建目录
func (o *OpenList) Mkdir(ctx context.Context, path string) error {
	_, err := o.post(ctx, "/api/fs/mkdir", map[string]any{"path": path})
	return err
}

// Move 移动条目（names 为 srcDir 下的条目名列表）
func (o *OpenList) Move(ctx context.Context, srcDir, dstDir string, names []string) error {
	_, err := o.post(ctx, "/api/fs/move", map[string]any{"src_dir": srcDir, "dst_dir": dstDir, "names": names})
	return err
}

// SplitPath 把完整路径拆为父目录与条目名；根级父目录为 "/"
func SplitPath(path string) (dir, name string) {
	path = strings.TrimSuffix(path, "/")
	parent, base, found := strings.CutLast(path, "/")
	if !found {
		return "/", path
	}
	if parent == "" {
		parent = "/"
	}
	return parent, base
}

// DownloadURL 构造路径兼容模式的直链 URL（OpenList /d/ 下载路径）
// 若配置了 StrmBase 则使用它，否则使用存储自身地址
func (o *OpenList) DownloadURL(path string) string {
	return o.base + "/d" + path
}

// Base 返回存储基地址
func (o *OpenList) Base() string { return o.base }
