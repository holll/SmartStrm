package db

import (
	"path/filepath"
	"testing"
)

func TestArtifactStorePersistsAndIsolatesOutputDirectories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifacts.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a := Artifact{Path: "child/movie.STRM", SourceKey: "first", RemotePath: "/movie.mkv", Kind: "strm", Checksum: "first digest", Size: 42}
	b := a
	b.SourceKey = "second"
	b.RemotePath = "/other.mkv"
	if err := d.SaveArtifacts("/out/a", []Artifact{a}); err != nil {
		_ = d.Close()
		t.Fatal(err)
	}
	if err := d.SaveArtifacts("/out/b", []Artifact{b}); err != nil {
		_ = d.Close()
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, err := d.LoadArtifacts("/out/a"); err != nil || len(got) != 1 || got[a.Path] != a {
		t.Fatal(got, err)
	}
	if err := d.DeleteArtifacts("/out/a", []string{a.Path}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.LoadArtifacts("/out/a"); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := d.LoadArtifacts("/out/b"); err != nil || len(got) != 1 || got[b.Path] != b {
		t.Fatal(got, err)
	}
}
