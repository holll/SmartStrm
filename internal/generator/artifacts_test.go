package generator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smartstrm/internal/config"
	"smartstrm/internal/driver"
)

func TestCleanupRequiresOwnershipAndConfirmedAbsence(t *testing.T) {
	cfg, task, database, dir := setup(t)
	task.KeepLocalAst = true
	task.Plugins = map[string]config.PluginConfig{"custom_strm_name": {"enabled": true, "custom_name": "{name}.STRM"}}
	ctx := context.Background()
	legacy := filepath.Join(dir, "legacy.STRM")
	put(t, legacy, "legacy file")
	put(t, filepath.Join(dir, "local.mkv"), "unmanaged")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "asset") }))
	defer upstream.Close()
	list := []driver.File{{Name: "legacy.mp4"}, {Name: "gone.mp4"}, {Name: "omitted.mp4"}, {Name: "unknown.mp4"}, {Name: "changed.mp4"}, {Name: "poster.nfo", Size: 5}}
	drv := mockDriver{base: upstream.URL, list: func(context.Context, string) ([]driver.File, error) { return list, nil }}
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.Generated != 5 || r.Copied != 1 {
		t.Fatal(r)
	}
	put(t, filepath.Join(dir, "changed.STRM"), "modified locally")
	list = nil
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.Removed != 0 {
		t.Fatalf("driver without stat deleted or failed: %+v", r)
	}
	checked := make(map[string]bool)
	stat := func(_ context.Context, remote string) (driver.File, error) {
		checked[remote] = true
		switch remote {
		case "/gone.mp4", "/changed.mp4":
			return driver.File{}, driver.ErrNotFound
		case "/omitted.mp4":
			return driver.File{Name: "omitted.mp4"}, nil
		case "/unknown.mp4":
			return driver.File{}, errors.New("remote verification unavailable")
		default:
			t.Errorf("checked out-of-policy file %s", remote)
			return driver.File{}, driver.ErrNotFound
		}
	}
	if r := New(cfg, task, statMockDriver{drv, stat}, database).Run(ctx); len(r.Errors) != 0 || r.Removed != 1 || len(checked) != 4 {
		t.Fatalf("cleanup result=%+v, checked=%v", r, checked)
	}
	for _, rel := range []string{"legacy.STRM", "omitted.STRM", "unknown.STRM", "changed.STRM", "local.mkv", "poster.nfo"} {
		exists(t, filepath.Join(dir, rel))
	}
	if _, err := os.Stat(filepath.Join(dir, "gone.STRM")); !os.IsNotExist(err) {
		t.Fatalf("stale output retained: %v", err)
	}
}

func TestSyncWithoutDatabaseGeneratesButDoesNotDelete(t *testing.T) {
	cfg, task, _, dir := setup(t)
	ctx := context.Background()
	files := []driver.File{{Name: "movie.mp4"}}
	drv := statMockDriver{
		base: "http://mock.invalid",
		list: func(context.Context, string) ([]driver.File, error) { return files, nil },
		stat: func(context.Context, string) (driver.File, error) {
			t.Error("no persistent ownership; must not check deletion")
			return driver.File{}, driver.ErrNotFound
		},
	}
	if r := New(cfg, task, drv, nil).Run(ctx); len(r.Errors) != 0 || r.Generated != 1 {
		t.Fatal(r)
	}
	files = nil
	if r := New(cfg, task, drv, nil).Run(ctx); len(r.Errors) != 0 || r.Removed != 0 {
		t.Fatal(r)
	}
	exists(t, filepath.Join(dir, "movie.(mp4).strm"))
}

func TestOutputCollisionDoesNotPublishEitherSibling(t *testing.T) {
	for _, tc := range []struct {
		name   string
		files  []driver.File
		custom bool
	}{
		{"custom", []driver.File{{Name: "film.mp4"}, {Name: "film.mkv"}}, true},
		{"extension case", []driver.File{{Name: "film.MP4"}, {Name: "film.mp4"}}, false},
		{"copied asset", []driver.File{{Name: "film.mp4"}, {Name: "film.(mp4).strm"}}, false},
		{"directory", []driver.File{{Name: "film.mp4"}, {Name: "film.(mp4).strm", IsDir: true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, task, database, dir := setup(t)
			cfg.STRM.MediaExt = []string{"mp4", "mkv"}
			cfg.STRM.CopyExt = []string{"strm"}
			if tc.custom {
				task.Plugins = map[string]config.PluginConfig{"custom_strm_name": {"enabled": true, "custom_name": "{name}.strm"}}
			}
			drv := mockDriver{list: func(context.Context, string) ([]driver.File, error) { return tc.files, nil }}
			r := New(cfg, task, drv, database).Run(context.Background())
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 || r.Generated != 0 || r.Copied != 0 || !strings.Contains(strings.Join(r.Errors, " "), "输出路径冲突") {
				t.Fatalf("entries=%v, err=%v, result=%+v", entries, err, r)
			}
		})
	}
}

func TestCopyValidatesStreamAndRefreshesSameLength(t *testing.T) {
	cfg, task, database, dir := setup(t)
	ctx := context.Background()
	type response struct {
		body    string
		chunked bool
	}
	responses := make(chan response, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case res := <-responses:
			if res.chunked {
				w.(http.Flusher).Flush()
			}
			fmt.Fprint(w, res.body)
		default:
			t.Error("unexpected download")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer upstream.Close()
	modified := time.Unix(100, 0)
	drv := mockDriver{base: upstream.URL, list: func(context.Context, string) ([]driver.File, error) {
		return []driver.File{{Name: "asset.nfo", Modified: modified, Size: 4}}, nil
	}}
	check := func(want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, "asset.nfo"))
		if err != nil || string(got) != want {
			t.Fatalf("got=%q, err=%v, want=%q", got, err, want)
		}
	}
	responses <- response{body: "good"}
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.Copied != 1 {
		t.Fatal(r)
	}
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.Skipped != 1 {
		t.Fatal(r)
	}
	modified = modified.Add(time.Second)
	for _, body := range []string{"bad", "longer"} {
		responses <- response{body: body, chunked: true}
		if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) == 0 || r.Copied != 0 {
			t.Fatal(r)
		}
		check("good")
	}
	responses <- response{body: "next"}
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.Copied != 1 {
		t.Fatal(r)
	}
	check("next")
}

func TestRebuildInvalidatesOtherConfigurationCache(t *testing.T) {
	cfg, task, database, dir := setup(t)
	task.Incremental = true
	ctx := context.Background()
	drv := mockDriver{base: "http://remote.invalid", list: func(_ context.Context, remote string) ([]driver.File, error) {
		if remote == "/" {
			return []driver.File{{Name: "child", IsDir: true, Modified: time.Unix(20, 0)}}, nil
		}
		return []driver.File{{Name: "film.mp4"}}, nil
	}}
	cfg.STRM.StrmBase = "http://a.invalid"
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.Generated != 1 {
		t.Fatal(r)
	}
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.SkippedDirs != 1 {
		t.Fatal(r)
	}
	other := cfg.Snapshot()
	other.STRM.StrmBase = "http://b.invalid"
	if r := New(other, task, drv, database).RunWithOptions(ctx, RunOptions{RebuildSTRM: true}); len(r.Errors) != 0 || r.Generated != 1 {
		t.Fatal(r)
	}
	if r := New(cfg, task, drv, database).Run(ctx); len(r.Errors) != 0 || r.Generated != 1 || r.SkippedDirs != 0 {
		t.Fatal(r)
	}
	got, err := os.ReadFile(filepath.Join(dir, "child", "film.(mp4).strm"))
	if want := "http://a.invalid/d/child/film.mp4"; err != nil || string(got) != want {
		t.Fatalf("got=%q, err=%v, want=%q", got, err, want)
	}
}
