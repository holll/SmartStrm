// Package generator 实现 STRM 生成核心：扫描远端 → 过滤 → 插件 → 生成 .strm
package generator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"smartstrm/internal/config"
	"smartstrm/internal/db"
	"smartstrm/internal/driver"
	"smartstrm/internal/plugins"
)

// Result 一次任务运行的统计结果
type Result struct {
	Generated   int      `json:"generated"`    // 生成 STRM 数
	Copied      int      `json:"copied"`       // 复制文件数
	Removed     int      `json:"removed"`      // 同步模式清理数
	Skipped     int      `json:"skipped"`      // 跳过文件数
	SkippedDirs int      `json:"skipped_dirs"` // 跳过目录数
	ListFailed  int      `json:"list_failed"`  // 读取目录失败数
	Errors      []string `json:"errors"`
}

// Logger 任务日志接口
type Logger interface {
	Logf(level, format string, args ...any)
}

// Generator 单次任务生成器
type Generator struct {
	cfg     *config.Config
	task    *config.Task
	drv     driver.Driver
	db      *db.DB
	env     *plugins.Env
	taskDir string // save_dir/任务名
	result  *Result
	client  *http.Client
	logger  Logger
	options RunOptions

	// The manifest is the only proof that a local file may be cleaned up.
	artifacts        map[string]db.Artifact
	pendingArtifacts []db.Artifact
	seenOutputs      map[string]bool
	sourceKey        string
	// 目录时间检查缓存: remotePath → 上次扫描时的远端 mtime(unix)（持久化于 SQLite dir_cache 表）
	dirCache map[string]int64
}

// New 创建生成器
func New(cfg *config.Config, task *config.Task, drv driver.Driver, database *db.DB) *Generator {
	snapshot := cfg.Snapshot()
	taskCopy := *task
	taskCopy.Plugins = config.ClonePlugins(task.Plugins)
	cfg = snapshot
	task = &taskCopy
	return &Generator{
		cfg:     cfg,
		task:    task,
		drv:     drv,
		db:      database,
		taskDir: filepath.Join(cfg.STRM.SaveDir, task.Name),
		client:  &http.Client{Timeout: 60 * time.Second},
	}
}

// SetLogger 设置任务日志输出
func (g *Generator) SetLogger(l Logger) { g.logger = l }

func (g *Generator) logf(level, format string, args ...any) {
	if g.logger != nil {
		g.logger.Logf(level, format, args...)
	}
}

// RunOptions applies only to one run, never to persisted task configuration.
// RebuildSTRM bypasses directory caching, writes only STRM, and never cleans up.
type RunOptions struct {
	RebuildSTRM bool
}

// Run 执行普通增量/同步生成。
func (g *Generator) Run(ctx context.Context) *Result {
	return g.RunWithOptions(ctx, RunOptions{})
}

// RunWithOptions executes with explicit, non-persistent operation semantics.
func (g *Generator) RunWithOptions(ctx context.Context, options RunOptions) *Result {
	g.options = options
	g.env = plugins.EnvForTask(ctx, g.cfg, g.task)
	g.result = &Result{}
	if err := config.ValidatePlugins(plugins.MergeConfig(g.cfg.Plugins, g.task.Plugins)); err != nil {
		g.result.Errors = append(g.result.Errors, err.Error())
		return g.result
	}

	// 汇总与结束日志统一在 defer 输出，确保所有返回路径（含创建目录失败提前返回）都有统计行
	defer func() {
		g.logf("INFO", "【生成文件完成】 生成 %d 个，复制 %d 个，跳过 %d 个，跳过目录 %d 个，读取目录失败 %d 个",
			g.result.Generated, g.result.Copied, g.result.Skipped, g.result.SkippedDirs, g.result.ListFailed)
		if ctx.Err() != nil {
			g.logf("WARN", "任务被停止")
		} else {
			g.logf("INFO", "任务完成。")
		}
	}()

	safeDir, err := config.TaskDir(g.cfg.STRM.SaveDir, g.task.Name)
	if err != nil {
		g.result.Errors = append(g.result.Errors, err.Error())
		return g.result
	}
	g.taskDir = safeDir
	g.dirCache = make(map[string]int64)
	g.seenOutputs = make(map[string]bool)
	g.artifacts = make(map[string]db.Artifact)
	g.pendingArtifacts = nil
	g.sourceKey = g.artifactSourceKey()
	if g.db != nil {
		g.artifacts, err = g.db.LoadArtifacts(g.taskDir)
		if err != nil {
			g.result.Errors = append(g.result.Errors, fmt.Sprintf("读取托管产物失败: %v", err))
			return g.result
		}
	}
	if err := os.MkdirAll(g.taskDir, 0o755); err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("创建目录失败: %v", err))
		return g.result
	}
	if g.options.RebuildSTRM {
		// Rebuilding B may change files still certified by A's active cache.
		// Invalidate every namespace before writing and do not publish a new one.
		if g.db != nil {
			if err := g.db.InvalidateDirCache(g.task.Name); err != nil {
				g.result.Errors = append(g.result.Errors, fmt.Sprintf("清除重建缓存失败: %v", err))
				return g.result
			}
		}
		g.logf("INFO", "强制重建 STRM：保留刮削文件及所有孤立本地文件，不执行同步清理")
	} else {
		g.loadDirCache()
	}

	// 任务信息块（仿原版日志格式）
	yn := func(b bool) string {
		if b {
			return "True"
		}
		return "False"
	}
	g.logf("INFO", "==================================================")
	g.logf("INFO", "开始任务: %s", g.task.Name)
	g.logf("INFO", "任务类型: 生成 STRM")
	g.logf("INFO", "远端路径: %s", g.task.StoragePath)
	g.logf("INFO", "增量同步: %s", yn(g.task.Incremental))
	g.logf("INFO", "目录时间检查: %s", yn(g.task.DirTimeCheck))
	g.logf("INFO", "保存目录: %s", filepath.ToSlash(g.taskDir))
	g.logf("INFO", "==================================================")
	g.logf("INFO", ">>> 开始生成")
	complete := g.walkDir(ctx, g.task.StoragePath, "", 0)
	// Even a partial scan may have published files. Save those records before
	// considering cleanup; a manifest failure must never authorize deletion.
	g.flushArtifacts()
	complete = complete && ctx.Err() == nil && len(g.result.Errors) == 0

	if complete && !g.options.RebuildSTRM && !g.task.Incremental {
		g.logf("INFO", "同步模式：清理远端已不存在的本地文件")
		g.cleanupLocal(ctx)
	}
	complete = complete && ctx.Err() == nil && len(g.result.Errors) == 0
	if complete && !g.options.RebuildSTRM {
		g.saveDirCache()
	} else if g.db != nil && !g.options.RebuildSTRM {
		if err := g.db.DeleteDirCache(g.cacheKey()); err != nil {
			g.result.Errors = append(g.result.Errors, fmt.Sprintf("清除失败任务缓存失败: %v", err))
		}
	}
	return g.result
}

// walkDir 递归扫描远端目录并生成
// mtime 为该目录条目（来自父目录列表）的修改时间，0 表示根目录不记录
// 返回 false 表示目录未完整处理（列表失败/任务被停止/子目录失败），
// 此时不记录 mtime 缓存，下次运行仍会扫描，避免「目录已建但 strm 未生成」被跳过
func (g *Generator) walkDir(ctx context.Context, remotePath, localRel string, mtime int64) bool {
	if ctx.Err() != nil {
		return false
	}
	errorsBefore := len(g.result.Errors)
	g.logf("INFO", "读取目录: %s", remotePath)
	files, err := g.drv.List(ctx, remotePath)
	if err != nil {
		msg := fmt.Sprintf("读取目录失败: %s (%v)", remotePath, err)
		g.result.Errors = append(g.result.Errors, msg)
		g.result.ListFailed++
		g.logf("ERROR", "%s", msg)
		return false
	}
	if !g.delayList(ctx) {
		return false
	}

	localDir := g.taskDir
	if localRel != "" {
		localDir = filepath.Join(g.taskDir, filepath.FromSlash(localRel))
	}
	if localRel != "" {
		if err := safeLocal(g.taskDir, localDir); err != nil {
			g.result.Errors = append(g.result.Errors, err.Error())
			return false
		}
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		g.result.Errors = append(g.result.Errors, err.Error())
		return false
	}

	entries, ok := g.planOutputs(ctx, remotePath, localRel, files)
	if !ok {
		return false
	}
	for _, e := range entries {
		if ctx.Err() != nil || len(g.result.Errors) > errorsBefore {
			return false
		}
		if e.file.IsDir {
			if !g.options.RebuildSTRM && g.task.Incremental && g.task.DirTimeCheck && g.dirUnchanged(remotePath, e.file) {
				g.logf("DEBUG", "目录未变化跳过: %s", e.remote)
				g.result.SkippedDirs++
				continue
			}
			if !g.walkDir(ctx, e.remote, e.rel, e.file.Modified.Unix()) {
				return false
			}
			continue
		}
		if e.kind == artifactSTRM {
			g.generateStrm(ctx, e)
		} else {
			g.copyFile(ctx, e)
		}
	}

	if ctx.Err() != nil || len(g.result.Errors) > errorsBefore {
		return false
	}
	// 目录完整处理成功后才记录 mtime，供下次目录时间检查
	if mtime > 0 {
		g.dirCache[remotePath] = mtime
	}
	return true
}

type output struct {
	file              driver.File
	rel, remote, kind string
	existed           bool
}

// planOutputs validates the whole sibling set before writing a single target.
// A directory, generated STRM and copied asset all occupy the same namespace.
func (g *Generator) planOutputs(ctx context.Context, remotePath, localRel string, files []driver.File) ([]output, bool) {
	entries := make([]output, 0, len(files))
	targets := make(map[string]string, len(files))
	for _, f := range files {
		if ctx.Err() != nil {
			return nil, false
		}
		if !safeComponent(f.Name) {
			g.result.Errors = append(g.result.Errors, "非法远端文件名: "+f.Name)
			return nil, false
		}
		if g.skipByPlugins(f.Name, f.IsDir) {
			g.logf("DEBUG", "关键词过滤跳过: %s/%s", remotePath, f.Name)
			if f.IsDir {
				g.result.SkippedDirs++
			} else {
				g.result.Skipped++
			}
			continue
		}
		e := output{file: f, remote: joinRemote(remotePath, f.Name)}
		reserveOnly := false
		name := f.Name
		if !f.IsDir {
			ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(f.Name), "."))
			switch {
			case g.isMediaExt(ext):
				if g.env.MediaSize > 0 && f.Size < int64(g.env.MediaSize)*1024*1024 {
					g.result.Skipped++
					continue
				}
				e.kind = artifactSTRM
				name = g.strmName(f.Name, ext)
				if !safeComponent(name) || !strings.EqualFold(filepath.Ext(name), ".strm") {
					g.result.Errors = append(g.result.Errors, "非法 STRM 文件名: "+name)
					return nil, false
				}
			case g.isCopyExt(ext):
				e.kind = artifactCopy
				reserveOnly = g.options.RebuildSTRM
			default:
				continue
			}
		}
		e.rel = filepath.ToSlash(filepath.Join(localRel, name))
		// Use a conservative comparison so output trees remain safe when served
		// from a case-insensitive or Windows-mounted filesystem.
		key := strings.ToLower(name)
		if previous, found := targets[key]; found {
			g.result.Errors = append(g.result.Errors, fmt.Sprintf("输出路径冲突 %s: %s 与 %s", e.rel, previous, e.remote))
			return nil, false
		}
		targets[key] = e.remote
		if reserveOnly {
			continue
		}
		if e.kind != "" {
			local := filepath.Join(g.taskDir, filepath.FromSlash(e.rel))
			if err := safeLocal(g.taskDir, local); err != nil {
				g.result.Errors = append(g.result.Errors, err.Error())
				return nil, false
			}
			st, err := os.Lstat(local)
			switch {
			case err == nil && st.Mode().IsRegular():
				e.existed = true
				if a, ok := g.artifacts[e.rel]; ok && (a.RemotePath != e.remote || a.Kind != e.kind) {
					g.result.Errors = append(g.result.Errors, fmt.Sprintf("输出路径冲突 %s: 已归属 %s，不能覆盖为 %s", e.rel, a.RemotePath, e.remote))
					return nil, false
				}
			case os.IsNotExist(err):
			case err != nil:
				g.result.Errors = append(g.result.Errors, err.Error())
				return nil, false
			default:
				g.result.Errors = append(g.result.Errors, "输出目标不是普通文件: "+e.rel)
				return nil, false
			}
		}
		entries = append(entries, e)
	}
	return entries, true
}

func (g *Generator) strmName(fileName, ext string) string {
	name := strings.TrimSuffix(fileName, filepath.Ext(fileName))
	for _, p := range plugins.List() {
		if nf, ok := p.(plugins.NameFormatter); ok && p.Enabled(g.env.PluginConfig(p)) {
			if s := nf.FormatName(g.env, name, ext); s != "" {
				return s
			}
		}
	}
	return fmt.Sprintf("%s.(%s).strm", name, ext)
}

func (g *Generator) generateStrm(ctx context.Context, e output) {
	content := g.buildContent(e.remote)
	for _, p := range plugins.List() {
		if cm, ok := p.(plugins.ContentModifier); ok && p.Enabled(g.env.PluginConfig(p)) {
			content = cm.ModifyContent(g.env, content)
		}
	}
	localPath := filepath.Join(g.taskDir, filepath.FromSlash(e.rel))
	if err := writeSTRMContext(ctx, localPath, content); err != nil {
		msg := fmt.Sprintf("写入 %s 失败: %v", localPath, err)
		g.result.Errors = append(g.result.Errors, msg)
		g.logf("ERROR", "%s", msg)
		return
	}
	g.recordArtifact(e.rel, e.remote, e.kind, fmt.Sprintf("%x", sha256.Sum256([]byte(content))), e.file, e.existed)
	g.seenOutputs[e.rel] = true
	g.result.Generated++
	g.logf("INFO", "生成 %s → %s", e.remote, localPath)
}

// buildContent 构建 STRM 内容：{base}/d/{路径}（路径兼容模式，直链解析交给 OpenList）
func (g *Generator) buildContent(remoteFull string) string {
	base := g.cfg.STRM.StrmBase
	if base == "" {
		base = g.drv.(interface{ Base() string }).Base()
	}
	base = strings.TrimSuffix(base, "/")
	if g.cfg.STRM.URLEncode {
		return base + "/d" + escapePath(remoteFull)
	}
	return base + "/d" + remoteFull
}

// copyFile validates the download before replacing any previous file.
func (g *Generator) copyFile(ctx context.Context, e output) {
	f := e.file
	dst := filepath.Join(g.taskDir, filepath.FromSlash(e.rel))
	if a, ok := g.artifacts[e.rel]; ok && e.existed && f.Size >= 0 && !f.Modified.IsZero() &&
		a.SourceKey == g.sourceKey && a.Size == f.Size && a.RemoteModified == f.Modified.UTC().Format(time.RFC3339Nano) {
		if old, err := os.Open(dst); err == nil {
			unchanged := matchesArtifact(ctx, old, a.Checksum)
			_ = old.Close()
			if unchanged {
				g.seenOutputs[e.rel] = true
				g.result.Skipped++
				return
			}
		}
	}

	base := g.drv.(interface{ Base() string }).Base()
	dlURL := strings.TrimSuffix(base, "/") + "/d" + escapePath(e.remote)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		g.result.Errors = append(g.result.Errors, err.Error())
		return
	}
	// Keep Content-Length comparable to the listed object size.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := g.client.Do(req)
	if err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("下载 %s 失败: %v", f.Name, err))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("下载 %s: HTTP %d", f.Name, resp.StatusCode))
		return
	}
	expected := f.Size
	if expected < 0 {
		expected = resp.ContentLength
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("下载 %s: 意外的内容编码 %s", f.Name, encoding))
		return
	}
	if expected < 0 || resp.ContentLength >= 0 && resp.ContentLength != expected {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("下载 %s: 无法确认文件大小 (列表=%d，响应=%d)", f.Name, f.Size, resp.ContentLength))
		return
	}
	out, err := os.CreateTemp(filepath.Dir(dst), ".smartstrm-copy-*")
	if err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("创建临时文件失败: %v", err))
		return
	}
	tmp := out.Name()
	if err := out.Chmod(0o644); err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("设置文件权限失败: %v", finishCopy(out, err, tmp, dst, os.Rename)))
		return
	}
	hash := sha256.New()
	w := io.MultiWriter(out, hash)
	n, copyErr := io.Copy(w, io.LimitReader(resp.Body, expected))
	if copyErr == nil && n != expected {
		copyErr = fmt.Errorf("文件大小不符: 收到 %d 字节，预期 %d 字节", n, expected)
	}
	if copyErr == nil {
		// Read beyond the expected length without writing any more bytes. This
		// catches oversized chunked bodies and surfaces stream errors at EOF.
		var extra [1]byte
		switch more, err := io.ReadFull(resp.Body, extra[:]); {
		case more != 0:
			copyErr = fmt.Errorf("文件超过预期的 %d 字节", expected)
		case err != io.EOF:
			copyErr = err
		}
	}
	if err := finishCopy(out, copyErr, tmp, dst, func(src, dst string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return os.Rename(src, dst)
	}); err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("复制 %s 失败: %v", dst, err))
		return
	}
	g.recordArtifact(e.rel, e.remote, e.kind, fmt.Sprintf("%x", hash.Sum(nil)), f, e.existed)
	g.seenOutputs[e.rel] = true
	g.result.Copied++
	g.logf("INFO", "复制 %s → %s", e.remote, dst)
	g.delayCopy(ctx)
}

// ============ 目录时间检查（缓存持久化于 SQLite） ============

func (g *Generator) loadDirCache() {
	if g.db == nil {
		return
	}
	cache, err := g.db.LoadDirCacheNamespace(g.task.Name, g.cacheKey())
	if err != nil {
		g.logf("WARN", "读取目录时间缓存失败: %v", err)
		return
	}
	g.dirCache = cache
}

func (g *Generator) saveDirCache() {
	if g.db == nil {
		return
	}
	if err := g.db.SaveDirCacheNamespace(g.task.Name, g.cacheKey(), g.dirCache); err != nil {
		g.logf("WARN", "保存目录时间缓存失败: %v", err)
	}
}

// dirUnchanged 远端目录 mtime 未超过本地缓存则视为未变化
// f 为该目录条目（来自父目录列表），remotePath 为父目录
func (g *Generator) dirUnchanged(parentRemote string, f driver.File) bool {
	if f.Modified.IsZero() {
		return false // mtime 未知，不能跳过
	}
	full := joinRemote(parentRemote, f.Name)
	last, ok := g.dirCache[full]
	if !ok {
		return false // 首次见到，需扫描
	}
	return f.Modified.Unix() <= last
}

// ============ 工具函数 ============

// skipByPlugins 应用关键词过滤插件
func (g *Generator) skipByPlugins(name string, isDir bool) bool {
	if g.env == nil {
		return false
	}
	for _, p := range plugins.List() {
		if flt, ok := p.(plugins.Filter); ok && p.Enabled(g.env.PluginConfig(p)) {
			if flt.ShouldSkip(g.env, name, isDir) {
				return true
			}
		}
	}
	return false
}

func (g *Generator) isMediaExt(ext string) bool {
	return slices.Contains(g.env.MediaExt, ext)
}

func (g *Generator) isCopyExt(ext string) bool {
	return slices.Contains(g.env.CopyExt, ext)
}

func (g *Generator) delayList(ctx context.Context) bool {
	if g.env != nil {
		return waitContext(ctx, g.env.DelayAfter)
	}
	return ctx.Err() == nil
}

func (g *Generator) delayCopy(ctx context.Context) {
	if g.env == nil {
		return
	}
	for _, p := range plugins.List() {
		if d, ok := p.(plugins.Delay); ok && p.Enabled(g.env.PluginConfig(p)) {
			if t := d.CopyDelay(g.env); t > 0 {
				if !waitContext(ctx, t) {
					return
				}
			}
		}
	}
}

func joinRemote(dir, name string) string {
	if dir == "" || dir == "/" {
		return "/" + name
	}
	return strings.TrimSuffix(dir, "/") + "/" + name
}

func relFrom(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

func writeStrm(path, content string) error { return WriteSTRM(path, content) }

// WriteSTRM atomically publishes content after successful write and close.
func WriteSTRM(path, content string) error {
	return writeSTRMContext(context.Background(), path, content)
}

func writeSTRMContext(ctx context.Context, path, content string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(path), ".smartstrm-strm-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	if err := out.Chmod(0o644); err != nil {
		return finishCopy(out, err, tmp, path, os.Rename)
	}
	_, err = io.WriteString(out, content)
	return finishCopy(out, err, tmp, path, func(src, dst string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return os.Rename(src, dst)
	})
}

// escapePath URL 编码路径（保留 /）
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func waitContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
func safeComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00:")
}
func safeLocal(root, dst string) error {
	rel, err := filepath.Rel(root, dst)
	if err != nil {
		return err
	}
	_, err = config.TaskDir(root, filepath.ToSlash(rel))
	return err
}

// finishCopy never publishes a partially written or unsuccessfully closed file.
func finishCopy(out io.Closer, copyErr error, tmp, dst string, rename func(string, string) error) error {
	closeErr := out.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil {
		copyErr = rename(tmp, dst)
	}
	if copyErr != nil {
		_ = os.Remove(tmp)
	}
	return copyErr
}

// A configuration-addressed namespace prevents in-flight old runs from overwriting
// the cache of a new configuration. Legacy unversioned caches are never trusted.
func (g *Generator) cacheKey() string {
	var storage config.Storage
	for _, st := range g.cfg.Storages {
		if st.Name == g.task.Storage {
			storage = st
			break
		}
	}
	data, _ := json.Marshal(struct {
		STRM    config.STRMConfig
		Task    *config.Task
		Plugins map[string]config.PluginConfig
		Storage config.Storage
	}{g.cfg.STRM, g.task, g.cfg.Plugins, storage})
	return fmt.Sprintf("%s\x00%x", g.task.Name, sha256.Sum256(data))
}
