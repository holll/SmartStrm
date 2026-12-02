package webhook

import (
	"context"
	"errors"
	"slices"
	"testing"

	"smartstrm/internal/config"
	"smartstrm/internal/driver"
)

func TestWithinPathDirectoryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		value, prefix string
		want          bool
	}{
		{"/media/show", "/media", true}, {"/media", "/media/", false}, {"/media2/show", "/media", false},
		{"/media/show", "", false}, {"relative", "/media", false}, {"/anything", "/", true},
	} {
		if got := withinPath(tc.value, tc.prefix); got != tc.want {
			t.Errorf("withinPath(%q,%q)=%v, want %v", tc.value, tc.prefix, got, tc.want)
		}
	}
}

func TestMappedMediaPath(t *testing.T) {
	for _, tc := range []struct {
		name, embyRoot, itemPath, storageRoot, allowed, want string
	}{
		{"posix", "/strm/", "/strm/media/Family Movie.(mkv).strm", "/remote", "/remote/media", "/remote/media/Family Movie.mkv"},
		{"windows drive", `D:\Media\STRM`, `d:/media/strm/Films/Family Movie.(mp4).strm`, "/remote/", "/remote/Films/", "/remote/Films/Family Movie.mp4"},
		{"windows UNC", `\\MediaHost\share\STRM`, `\\mediahost\SHARE\strm\Films\Family Movie.(mp4).strm`, "/", "/Films", "/Films/Family Movie.mp4"},
		{"top level file", "/strm", "/strm/Family Movie.(mkv).strm", "/remote", "/remote", "/remote/Family Movie.mkv"},
		{"not under source", "/strm", "/strm archive/Films/Family Movie.(mkv).strm", "/remote", "/remote/Films", ""},
		{"wrong volume", `D:\strm`, `E:\strm\Films\Family Movie.(mkv).strm`, "/remote", "/remote/Films", ""},
		{"wrong UNC share", `\\host\share\STRM`, `\\host\other\STRM\Films\Family Movie.(mkv).strm`, "/remote", "/remote/Films", ""},
		{"directory", "/strm", "/strm/Films/", "/remote", "/remote/Films", ""},
		{"custom name", "/strm", "/strm/Films/Family Movie.strm", "/remote", "/remote/Films", ""},
		{"last marker", "/strm", "/strm/Films/Movie.(Part 1).(mkv).strm", "/remote", "/remote/Films", "/remote/Films/Movie.(Part 1).mkv"},
		{"missing basename", "/strm", "/strm/Films/.(mkv).strm", "/remote", "/remote/Films", ""},
		{"missing extension", "/strm", "/strm/Films/Movie.().strm", "/remote", "/remote/Films", ""},
		{"wrong allowlist", "/strm", "/strm/Films/Family Movie.(mkv).strm", "/remote", "/remote/Archive", ""},
		{"wrong remote flavor", "/strm", "/strm/Films/Family Movie.(mkv).strm", `D:\Remote`, "/remote/Films", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mappedMediaPath(tc.itemPath, config.EmbyDeleteSync{
				StrmInEmby: tc.embyRoot, StoragePathMap: tc.storageRoot, AllowedPrefix: []string{tc.allowed},
			})
			if tc.want == "" {
				if err == nil {
					t.Fatalf("expected mapping to be rejected; got %q", got)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("mapping = (%q, %v), want %q", got, err, tc.want)
			}
		})
	}
}

// Tests record calls only; they never send a mutation to a running service.
type mediaDeleteStub struct {
	entries []driver.File
	file    driver.File
	listErr error
	statErr error
	calls   []string
}

func (s *mediaDeleteStub) ListRefresh(_ context.Context, dir string) ([]driver.File, error) {
	s.calls = append(s.calls, "list "+dir)
	return s.entries, s.listErr
}

func (s *mediaDeleteStub) Stat(_ context.Context, file string) (driver.File, error) {
	s.calls = append(s.calls, "stat "+file)
	return s.file, s.statErr
}

func (s *mediaDeleteStub) Remove(_ context.Context, file string) error {
	s.calls = append(s.calls, "remove "+file)
	return nil
}

func TestRemoveConfirmedMedia(t *testing.T) {
	const file = "/remote/Films/Family Movie.mkv"
	const listCall = "list /remote/Films"
	const statCall = "stat " + file
	exact := driver.File{Name: "Family Movie.mkv"}
	caseVariant := driver.File{Name: "Family Movie.MKV"}
	directory := driver.File{Name: exact.Name, IsDir: true}
	upstreamErr := errors.New("upstream unavailable")
	for _, tc := range []struct {
		name string
		stub mediaDeleteStub
		want []string
	}{
		{"confirmed file with unrelated siblings", mediaDeleteStub{entries: []driver.File{exact, {Name: "Another Movie.mkv"}, {Name: "Family Movie.srt"}}, file: exact}, []string{listCall, statCall, "remove " + file}},
		{"empty directory", mediaDeleteStub{}, []string{listCall}},
		{"directory instead of file", mediaDeleteStub{entries: []driver.File{directory}}, []string{listCall}},
		{"extension spelling differs", mediaDeleteStub{entries: []driver.File{caseVariant}}, []string{listCall}},
		{"ambiguous extension spelling", mediaDeleteStub{entries: []driver.File{exact, caseVariant}}, []string{listCall}},
		{"ambiguous basename spelling", mediaDeleteStub{entries: []driver.File{exact, {Name: "Family movie.mkv"}}}, []string{listCall}},
		{"listing failed", mediaDeleteStub{listErr: upstreamErr}, []string{listCall}},
		{"file became a directory", mediaDeleteStub{entries: []driver.File{exact}, file: directory}, []string{listCall, statCall}},
		{"stat lookup failed", mediaDeleteStub{entries: []driver.File{exact}, statErr: upstreamErr}, []string{listCall, statCall}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := removeConfirmedMedia(t.Context(), &tc.stub, file)
			wantSuccess := tc.want[len(tc.want)-1] == "remove "+file
			if (err == nil) != wantSuccess || !slices.Equal(tc.stub.calls, tc.want) {
				t.Fatalf("calls = %v, error = %v; want %v", tc.stub.calls, err, tc.want)
			}
		})
	}
}
