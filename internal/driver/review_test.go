package driver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestListResponseShapeAndEmptyDirectories(t *testing.T) {
	for _, tc := range []struct {
		data  string
		valid bool
	}{
		{`{}`, false}, {`null`, false}, {`{"total":0}`, false},
		{`{"content":null}`, false}, {`{"content":null,"total":1}`, false},
		{`{"content":[],"total":-1}`, false}, {`{"content":[],"total":null}`, false},
		{`{"content":[{}],"total":1}`, false},
		{`{"content":[{"name":"movie"}],"total":1}`, false},
		{`{"content":null,"total":0}`, true}, {`{"content":[],"total":0}`, true},
		{`{"content":[]}`, true},
	} {
		t.Run(tc.data, func(t *testing.T) {
			o := openListWithTestHandler(t, "", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"code":200,"data":%s}`, tc.data)
			})
			_, err := o.List(t.Context(), "/")
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
		})
	}
}

func TestListHonorsTotalAcrossShortPagesAndRejectsIncomplete(t *testing.T) {
	for _, mode := range []string{"short pages", "incomplete", "duplicate", "changed total"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			o := openListWithTestHandler(t, "", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req struct {
					Page int `json:"page"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("解析分页请求体: %v", err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				total := 2
				name := fmt.Sprint(req.Page)
				if req.Page == 2 {
					switch mode {
					case "incomplete":
						fmt.Fprint(w, `{"code":200,"data":{"content":[],"total":2}}`)
						return
					case "duplicate":
						name = "1"
					case "changed total":
						total = 3
					}
				}
				fmt.Fprintf(w, `{"code":200,"data":{"content":[{"name":%q,"is_dir":false}],"total":%d}}`, name, total)
			})
			files, err := o.List(t.Context(), "/")
			if mode == "short pages" {
				if n := calls.Load(); err != nil || len(files) != 2 || n != 2 {
					t.Fatal(files, err, n)
				}
			} else if err == nil {
				t.Fatal("accepted unsafe listing", files)
			}
		})
	}
}

func TestOpenListStatMissingObject(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		missing bool
	}{
		{"API missing", http.StatusOK, `{"code":404,"message":"object not found"}`, true},
		{"API wrapped missing", http.StatusOK, `{"code":500,"message":"failed to get object: object not found"}`, true},
		{"HTTP 404", http.StatusNotFound, `{"code":404,"message":"object not found"}`, false},
		{"API generic error", http.StatusOK, `{"code":500,"message":"backend error"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := openListWithTestHandler(t, "", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			_, err := o.Stat(t.Context(), "/movie.mp4")
			if err == nil || errors.Is(err, ErrNotFound) != tc.missing {
				t.Fatalf("Stat error = %v; want ErrNotFound: %v", err, tc.missing)
			}
		})
	}
}
