// SPDX-License-Identifier: Apache-2.0

package recipes

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

// OfficialURL 是 vLLM 官方配方的地址。镜像站的目录结构要和它一样。
const OfficialURL = "https://recipes.vllm.ai"

const (
	maxIndex  = 8 << 20
	maxRecipe = 4 << 20
	maxBundle = 64 << 20
	giveUp    = 8 // 连着失败这么多份就不再试：多半是断网，不是个别文件的问题
)

// Entry 是存下来的一份配方。
type Entry struct {
	ID   string          `json:"id"`
	ETag string          `json:"etag,omitempty"`
	Data json.RawMessage `json:"data"` // 精简过的配方
}

// Bundle 是某个时刻的全部配方，用作安装包里的快照。
type Bundle struct {
	Source   string             `json:"source"`
	License  string             `json:"license"`
	Taken    time.Time          `json:"taken"`
	Hardware map[string]Profile `json:"hardware"`
	Recipes  []Entry            `json:"recipes"`
}

// ReadBundle 读压缩过的快照。
func ReadBundle(b []byte) (*Bundle, error) {
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	raw, err := readAll(z, maxBundle)
	if err != nil {
		return nil, err
	}
	var out Bundle
	return &out, json.Unmarshal(raw, &out)
}

// Write 输出压缩过的快照。
func (b *Bundle) Write(w io.Writer) error {
	z, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(z).Encode(b); err != nil {
		return err
	}
	return z.Close()
}

// Fetcher 从官网或镜像站取配方。每次都取全部，不会只取某一个模型的：
// 那样对方看得出公司在用什么，私有仓库的名字也会发出去。
type Fetcher struct {
	Client *http.Client
	Base   string
	Rate   float64 // 每秒最多几个请求，0 表示不限
}

// Result 是一次更新的结果。
type Result struct {
	Hardware  map[string]Profile
	IDs       []string // 官方现在有哪些
	Changed   []Entry
	Unchanged int
	Failed    map[string]error // 取不到或读不懂的，继续用上一次的
	Stopped   error            // 连着失败太多，没有取完；已经取到的仍然有效
}

// Fetch 取全部配方。etags 是上一次每一份的标识，没变的对方只回一个 304。
// 总目录取不到或读不懂时返回错误；个别配方的问题记在 Failed 里。
func (f *Fetcher) Fetch(ctx context.Context, etags map[string]string) (*Result, error) {
	b, _, err := f.get(ctx, "/models.json", "", maxIndex)
	if err != nil {
		return nil, fmt.Errorf("取官方清单失败：%w", err)
	}
	var list []struct {
		ID   string `json:"hf_id"`
		Path string `json:"json"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("官方清单的格式变了：%w", err)
	}
	if len(list) == 0 {
		return nil, errors.New("官方清单是空的")
	}
	out := &Result{Failed: map[string]error{}}
	if b, _, err = f.get(ctx, "/taxonomy.json", "", maxIndex); err != nil {
		return nil, fmt.Errorf("取官方的卡型列表失败：%w", err)
	}
	if out.Hardware, err = parseHardware(b); err != nil {
		return nil, err
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := rate.NewLimiter(rate.Limit(f.Rate), 1)
	if f.Rate == 0 {
		limit.SetLimit(rate.Inf)
	}
	var mu sync.Mutex
	seen, streak := map[string]bool{}, 0
	g, c := errgroup.WithContext(work)
	g.SetLimit(8)
	for _, x := range list {
		if x.ID == "" || !strings.HasPrefix(x.Path, "/") || seen[x.ID] {
			continue
		}
		seen[x.ID] = true
		out.IDs = append(out.IDs, x.ID)
		g.Go(func() error {
			if err := limit.Wait(c); err != nil {
				return err
			}
			b, tag, err := f.get(c, x.Path, etags[x.ID], maxRecipe)
			var e Entry
			if err == nil && b != nil {
				e, err = trim(b, tag)
			}
			if c.Err() != nil {
				return c.Err()
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				out.Failed[x.ID] = err
				if streak++; streak >= giveUp {
					out.Stopped = fmt.Errorf("连着 %d 份都失败：%w", streak, err)
					cancel()
				}
				return nil
			case b == nil:
				out.Unchanged++
			default:
				e.ID = x.ID
				out.Changed = append(out.Changed, e)
			}
			streak = 0
			return nil
		})
	}
	if err := g.Wait(); err != nil && out.Stopped == nil {
		return nil, err
	}
	return out, nil
}

// trim 读懂一份配方，只留下用得到的部分。
func trim(b []byte, tag string) (Entry, error) {
	r, err := Parse(b)
	if err != nil {
		return Entry{}, err
	}
	data, err := json.Marshal(r)
	return Entry{ID: r.ID, ETag: tag, Data: data}, err
}

func parseHardware(b []byte) (map[string]Profile, error) {
	var t struct {
		Profiles map[string]Profile `json:"hardware_profiles"`
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("官方卡型列表的格式变了：%w", err)
	}
	if len(t.Profiles) == 0 {
		return nil, errors.New("官方的卡型列表是空的")
	}
	return t.Profiles, nil
}

// get 取一个文件。没变时返回空内容。
func (f *Fetcher) get(ctx context.Context, path, etag string, limit int64) (body []byte, tag string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	u, err := url.JoinPath(f.Base, path)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotModified && etag != "":
		return nil, etag, nil
	case resp.StatusCode != http.StatusOK:
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := readAll(resp.Body, limit)
	return b, resp.Header.Get("ETag"), err
}

func readAll(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("内容超过 %d MB", limit>>20)
	}
	return b, err
}

// Update 以 old 为底取一份最新的快照，没变的不重新下载。取不到的个别几份沿用旧的，超过 5% 就算失败。
func (f *Fetcher) Update(ctx context.Context, old *Bundle) (*Bundle, *Result, error) {
	have, tags := map[string]Entry{}, map[string]string{}
	for _, e := range old.Recipes {
		have[e.ID], tags[e.ID] = e, e.ETag
	}
	r, err := f.Fetch(ctx, tags)
	if err != nil {
		return nil, nil, err
	}
	if r.Stopped != nil {
		return nil, nil, r.Stopped
	}
	if len(r.Failed)*20 > len(r.IDs) {
		return nil, r, fmt.Errorf("%d 份里有 %d 份取不到或读不懂", len(r.IDs), len(r.Failed))
	}
	for _, e := range r.Changed {
		have[e.ID] = e
	}
	out := &Bundle{Source: f.Base, License: "Apache-2.0", Taken: time.Now().UTC().Truncate(time.Second), Hardware: r.Hardware}
	for _, id := range r.IDs {
		if e, ok := have[id]; ok {
			out.Recipes = append(out.Recipes, e)
		}
	}
	slices.SortFunc(out.Recipes, func(a, b Entry) int { return strings.Compare(a.ID, b.ID) })
	return out, r, nil
}
