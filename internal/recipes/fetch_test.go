// SPDX-License-Identifier: Apache-2.0

package recipes

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// site 是一个假的官网，记下别人要过什么。
type site struct {
	mu    sync.Mutex
	files map[string]string
	asked []string
}

func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[r.URL.Path]
	tag := fmt.Sprintf("%q", fmt.Sprint(len(b), strings.Count(b, "a")))
	switch {
	case !ok:
		http.NotFound(w, r)
	case r.Header.Get("If-None-Match") == tag:
		s.asked = append(s.asked, "304 "+r.URL.Path)
		w.WriteHeader(http.StatusNotModified)
	default:
		s.asked = append(s.asked, "200 "+r.URL.Path)
		w.Header().Set("ETag", tag)
		_, _ = w.Write([]byte(b))
	}
}

func sample(id string) string {
	return fmt.Sprintf(`{"hf_id":%q,"meta":{"title":"T"},"model":{"model_id":%q,"base_args":["--a","1"]},"variants":{"default":{"precision":"bf16"}}}`, id, id)
}

func newSite(ids ...string) *site {
	s := &site{files: map[string]string{"/taxonomy.json": `{"hardware_profiles":{"h200":{"brand":"NVIDIA","generation":"hopper","compute_arch":"sm90"}}}`}}
	var list []string
	for _, id := range ids {
		list = append(list, fmt.Sprintf(`{"hf_id":%q,"json":"/%s.json"}`, id, id))
		s.files["/"+id+".json"] = sample(id)
	}
	s.files["/models.json"] = "[" + strings.Join(list, ",") + "]"
	return s
}

func TestFetch(t *testing.T) {
	s := newSite("o/one", "o/two", "o/three")
	srv := httptest.NewServer(s)
	defer srv.Close()
	f := &Fetcher{Client: srv.Client(), Base: srv.URL}
	r, err := f.Fetch(t.Context(), nil)
	if err != nil || len(r.Changed) != 3 || r.Unchanged != 0 || len(r.Failed) != 0 || r.Hardware["h200"].Arch != "sm90" {
		t.Fatalf("第一次要取全部：%+v %v", r, err)
	}
	tags := map[string]string{}
	for _, e := range r.Changed {
		tags[e.ID] = e.ETag
	}

	s.asked = nil
	s.files["/o/two.json"] = strings.Replace(sample("o/two"), `"1"`, `"aaaa"`, 1)
	if r, err = f.Fetch(t.Context(), tags); err != nil || r.Unchanged != 2 || len(r.Changed) != 1 || r.Changed[0].ID != "o/two" {
		t.Fatalf("只有一份变了：%+v %v", r, err)
	}
	for _, want := range []string{"304 /o/one.json", "304 /o/three.json", "200 /o/two.json"} {
		if !slices.Contains(s.asked, want) {
			t.Errorf("没变的不该重新下载，缺 %s：%v", want, s.asked)
		}
	}

	// 一份坏了不影响别的。
	s.files["/o/one.json"] = `{"hf_id":"o/one","model":`
	s.files["/o/three.json"] = `{"hf_id":"o/three","model":{"model_id":"o/three","base_args":"--not-a-list"},"variants":{"default":{}}}`
	if r, err = f.Fetch(t.Context(), tags); err != nil || len(r.Failed) != 2 || r.Failed["o/one"] == nil || r.Failed["o/three"] == nil || len(r.IDs) != 3 {
		t.Fatalf("坏的两份应记在 Failed 里：%+v %v", r, err)
	}
}

func TestFetchBroken(t *testing.T) {
	ids := make([]string, 40)
	for i := range ids {
		ids[i] = fmt.Sprintf("o/m%02d", i)
	}
	for name, breakIt := range map[string]func(*site){
		"清单没了":     func(s *site) { delete(s.files, "/models.json") },
		"清单格式变了":   func(s *site) { s.files["/models.json"] = `{"models":[]}` },
		"清单是空的":    func(s *site) { s.files["/models.json"] = `[]` },
		"卡型列表格式变了": func(s *site) { s.files["/taxonomy.json"] = `[]` },
	} {
		s := newSite(ids...)
		breakIt(s)
		srv := httptest.NewServer(s)
		if _, err := (&Fetcher{Client: srv.Client(), Base: srv.URL}).Fetch(t.Context(), nil); err == nil {
			t.Errorf("%s：应该报错", name)
		}
		srv.Close()
	}

	s := newSite(ids...)
	for _, id := range ids {
		delete(s.files, "/"+id+".json")
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	r, err := (&Fetcher{Client: srv.Client(), Base: srv.URL}).Fetch(t.Context(), nil)
	if err != nil || r.Stopped == nil || len(r.Failed) > 2*giveUp {
		t.Fatalf("一直失败时应尽快停下：%v，失败 %d 份，%v", err, len(r.Failed), r.Stopped)
	}
}
