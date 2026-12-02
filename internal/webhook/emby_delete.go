package webhook

import (
	"context"
	"fmt"
	"path"
	"strings"

	"smartstrm/internal/config"
	"smartstrm/internal/driver"
)

// An Emby path belongs to the sender, not to the OS running SmartStrm.
// Keep its root separate from its components so a Windows volume never becomes
// part of a POSIX OpenList path.
type embySourcePath struct {
	root    string
	parts   []string
	windows bool
}

func parseEmbySourcePath(value string) (embySourcePath, bool) {
	var source embySourcePath
	switch {
	case len(value) >= 3 && isASCIILetter(value[0]) && value[1] == ':' && strings.ContainsRune(`/\`, rune(value[2])):
		source.root, source.windows = value[:2], true
		value = strings.ReplaceAll(value[3:], `\`, "/")
	case strings.HasPrefix(value, `\\`), strings.HasPrefix(value, "//"):
		source.windows = true
		parts, ok := splitPathComponents(strings.ReplaceAll(value[2:], `\`, "/"), true)
		if !ok || len(parts) < 2 {
			return embySourcePath{}, false
		}
		source.root = "//" + parts[0] + "/" + parts[1]
		source.parts = parts[2:]
		return source, true
	case strings.HasPrefix(value, "/") && !strings.ContainsRune(value, '\\'):
		source.root = "/"
		value = value[1:]
	default:
		return embySourcePath{}, false
	}
	var ok bool
	source.parts, ok = splitPathComponents(value, source.windows)
	return source, ok
}

func isASCIILetter(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z'
}

// value does not include the root. Allow a trailing slash for directory
// configuration, but reject empty or ambiguous interior components.
func splitPathComponents(value string, windows bool) ([]string, bool) {
	if value == "" {
		return nil, true
	}
	parts := strings.Split(strings.TrimSuffix(value, "/"), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, '\x00') {
			return nil, false
		}
		if windows && (strings.ContainsAny(part, `<>:"|?*`) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ")) {
			return nil, false
		}
	}
	return parts, true
}

func embyRelativePath(value, prefix string) ([]string, bool) {
	item, itemOK := parseEmbySourcePath(value)
	base, baseOK := parseEmbySourcePath(prefix)
	if !itemOK || !baseOK || item.windows != base.windows || len(item.parts) <= len(base.parts) ||
		strings.HasSuffix(value, "/") || item.windows && strings.HasSuffix(value, `\`) {
		return nil, false
	}
	equal := func(a, b string) bool {
		if item.windows {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	if !equal(item.root, base.root) {
		return nil, false
	}
	for i, part := range base.parts {
		if !equal(item.parts[i], part) {
			return nil, false
		}
	}
	return item.parts[len(base.parts):], true
}

func cleanRemotePath(value string) (string, bool) {
	relative, absolute := strings.CutPrefix(value, "/")
	if !absolute || strings.ContainsRune(relative, '\\') {
		return "", false
	}
	if _, ok := splitPathComponents(relative, false); !ok {
		return "", false
	}
	return path.Clean(value), true
}

// withinPath requires a strict descendant of a configured POSIX directory.
func withinPath(value, prefix string) bool {
	value, valueOK := cleanRemotePath(value)
	prefix, prefixOK := cleanRemotePath(prefix)
	return valueOK && prefixOK && value != prefix && strings.HasPrefix(value, strings.TrimSuffix(prefix, "/")+"/")
}

// Only the generator's default naming convention carries an original extension.
// A plain or custom .strm name is not enough to infer the source media file.
func sourceMediaName(strmName string) (string, bool) {
	strmExt := path.Ext(strmName)
	if !strings.EqualFold(strmExt, ".strm") {
		return "", false
	}
	encoded, ok := strings.CutSuffix(strings.TrimSuffix(strmName, strmExt), ")")
	if !ok {
		return "", false
	}
	base, ext, found := strings.CutLast(encoded, ".(")
	if !found || base == "" || ext == "" {
		return "", false
	}
	for _, c := range ext {
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9') {
			return "", false
		}
	}
	return base + "." + ext, true
}

func mappedMediaPath(embyPath string, settings config.EmbyDeleteSync) (string, error) {
	parts, ok := embyRelativePath(embyPath, settings.StrmInEmby)
	if !ok {
		return "", fmt.Errorf("非法路径，不是 strm 目录内的文件: %s", embyPath)
	}
	name, ok := sourceMediaName(parts[len(parts)-1])
	if !ok {
		return "", fmt.Errorf("无法从默认 STRM 文件名确认源文件: %s", embyPath)
	}
	base, ok := cleanRemotePath(settings.StoragePathMap)
	if !ok {
		return "", fmt.Errorf("存储映射必须是绝对 POSIX 路径")
	}
	remotePath := path.Join(base, strings.Join(parts[:len(parts)-1], "/"), name)
	for _, prefix := range settings.AllowedPrefix {
		if withinPath(remotePath, prefix) {
			return remotePath, nil
		}
	}
	return remotePath, fmt.Errorf("超出允许删除范围: %s", remotePath)
}

// A driver must explicitly support fresh lookup before it can delete media.
type mediaDeleteDriver interface {
	ListRefresh(context.Context, string) ([]driver.File, error)
	Stat(context.Context, string) (driver.File, error)
	Remove(context.Context, string) error
}

var _ mediaDeleteDriver = (*driver.OpenList)(nil)

func removeConfirmedMedia(ctx context.Context, drv mediaDeleteDriver, remotePath string) error {
	entries, err := drv.ListRefresh(ctx, path.Dir(remotePath))
	if err != nil {
		return fmt.Errorf("刷新源文件所在目录失败: %w", err)
	}
	name := path.Base(remotePath)
	matches := 0
	exactFile := false
	for _, entry := range entries {
		if !strings.EqualFold(entry.Name, name) {
			continue
		}
		// Generation lowercases the extension, and case-insensitive STRM
		// libraries can also collapse names that vary in stem case.
		matches++
		exactFile = exactFile || entry.Name == name && !entry.IsDir
	}
	if matches != 1 || !exactFile {
		return fmt.Errorf("未找到唯一且名称精确匹配的源文件: %s", remotePath)
	}
	file, err := drv.Stat(ctx, remotePath)
	if err != nil {
		return fmt.Errorf("确认源文件失败: %w", err)
	}
	if file.IsDir || file.Name != name {
		return fmt.Errorf("源文件已变化，拒绝删除: %s", remotePath)
	}
	if err := drv.Remove(ctx, remotePath); err != nil {
		return fmt.Errorf("删除 %s 失败: %w", remotePath, err)
	}
	return nil
}

// removeRemote returns the exact candidate even if lookup or removal fails.
func removeRemote(ctx context.Context, cfg *config.Config, embyPath string) (string, error) {
	settings := cfg.Webhook.EmbyDeleteSync
	remotePath, err := mappedMediaPath(embyPath, settings)
	if err != nil {
		return remotePath, err
	}
	for _, storage := range cfg.Storages {
		if storage.Name != settings.Storage {
			continue
		}
		drv, err := driver.New(storage.Driver, storage.URL, storage.Token)
		if err != nil {
			return remotePath, err
		}
		deleteDrv, ok := drv.(mediaDeleteDriver)
		if !ok {
			return remotePath, fmt.Errorf("存储 %s 不支持安全确认源文件", settings.Storage)
		}
		return remotePath, removeConfirmedMedia(ctx, deleteDrv, remotePath)
	}
	return remotePath, fmt.Errorf("删除存储 %s 不存在", settings.Storage)
}
