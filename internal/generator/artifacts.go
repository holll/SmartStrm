package generator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"smartstrm/internal/config"
	"smartstrm/internal/db"
	"smartstrm/internal/driver"
)

const (
	artifactSTRM  = "strm"
	artifactCopy  = "copy"
	artifactBatch = 256
)

// artifactSourceKey ties absence checks to the storage account used to publish.
// The DB never stores the credentials themselves in the manifest.
func (g *Generator) artifactSourceKey() string {
	storage := config.Storage{Name: g.task.Storage}
	for _, s := range g.cfg.Storages {
		if s.Name == g.task.Storage {
			storage = s
			break
		}
	}
	if storage.URL == "" {
		if drv, ok := g.drv.(interface{ Base() string }); ok {
			storage.URL = drv.Base()
		}
	}
	data, _ := json.Marshal(storage)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (g *Generator) recordArtifact(path, remote, kind, checksum string, f driver.File, existed bool) {
	if g.db == nil {
		return
	}
	if _, tracked := g.artifacts[path]; existed && !tracked {
		return // never turn a pre-existing unowned file into a deletion candidate
	}
	a := db.Artifact{Path: path, SourceKey: g.sourceKey, RemotePath: remote, Kind: kind,
		Checksum: checksum, RemoteModified: f.Modified.UTC().Format(time.RFC3339Nano), Size: f.Size}
	if g.artifacts[path] == a {
		return
	}
	g.artifacts[path] = a
	g.pendingArtifacts = append(g.pendingArtifacts, a)
	if len(g.pendingArtifacts) >= artifactBatch {
		g.flushArtifacts()
	}
}

func (g *Generator) flushArtifacts() {
	if len(g.pendingArtifacts) == 0 {
		return
	}
	if err := g.db.SaveArtifacts(g.taskDir, g.pendingArtifacts); err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("保存托管产物失败: %v", err))
		return
	}
	g.pendingArtifacts = g.pendingArtifacts[:0]
}

// remoteStatter is optional: drivers that only list a tree cannot certify that
// an individual unseen object has been deleted.
type remoteStatter interface {
	Stat(context.Context, string) (driver.File, error)
}

func (g *Generator) cleanupLocal(ctx context.Context) {
	if len(g.artifacts) == 0 {
		return
	}
	stat, ok := g.drv.(remoteStatter)
	if !ok {
		g.logf("WARN", "存储不支持精确查询，保留未见到的托管产物")
		return
	}
	var candidates []string
	for path, a := range g.artifacts {
		if a.SourceKey == g.sourceKey && !g.seenOutputs[path] &&
			(a.Kind == artifactSTRM || a.Kind == artifactCopy && !g.task.KeepLocalAst) {
			candidates = append(candidates, path)
		}
	}
	if len(candidates) == 0 {
		return
	}
	sort.Strings(candidates)
	root, err := os.OpenRoot(g.taskDir)
	if err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("打开同步清理目录失败: %v", err))
		return
	}
	defer root.Close()
	forgot := make([]string, 0, len(candidates))
	for _, path := range candidates {
		if ctx.Err() != nil {
			break
		}
		a := g.artifacts[path]
		local := filepath.Join(g.taskDir, filepath.FromSlash(path))
		if err := safeLocal(g.taskDir, local); err != nil {
			g.logf("WARN", "跳过无法确认的本地产物 %s: %v", path, err)
			continue
		}
		rel := filepath.FromSlash(path)
		before, err := root.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			forgot = append(forgot, path)
			continue
		}
		if err != nil || !before.Mode().IsRegular() {
			continue
		}
		if _, err := stat.Stat(ctx, a.RemotePath); !errors.Is(err, driver.ErrNotFound) {
			if err != nil {
				g.logf("WARN", "无法确认远端产物是否存在，保留 %s: %v", path, err)
			}
			continue
		}
		f, err := root.Open(rel)
		if err != nil {
			continue
		}
		matches := matchesArtifact(ctx, f, a.Checksum)
		_ = f.Close()
		after, err := root.Lstat(rel)
		if !matches || err != nil || !os.SameFile(before, after) ||
			before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || ctx.Err() != nil {
			continue
		}
		if err := root.Remove(rel); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				forgot = append(forgot, path)
			} else {
				g.result.Errors = append(g.result.Errors, fmt.Sprintf("清理 %s 失败: %v", local, err))
			}
			continue
		}
		forgot = append(forgot, path)
		g.result.Removed++
		g.logf("INFO", "清理（确认远端已不存在）: %s", local)
	}
	if err := g.db.DeleteArtifacts(g.taskDir, forgot); err != nil {
		g.result.Errors = append(g.result.Errors, fmt.Sprintf("更新托管产物失败: %v", err))
	}
}

func matchesArtifact(ctx context.Context, f io.Reader, checksum string) bool {
	h := sha256.New()
	_, err := io.Copy(h, contextReader{ctx, f})
	return err == nil && fmt.Sprintf("%x", h.Sum(nil)) == checksum
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}
