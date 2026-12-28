// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
)

const (
	hubPageSize = 20
	hubMaxPage  = 50
	hubTTL      = 10 * time.Minute
	hubTimeout  = 12 * time.Second
)

// hubCache 暂存上游的搜索结果。放不放得下随集群变化，不缓存。
type hubCache struct {
	mu   sync.Mutex
	rows map[string]hubEntry
}

type hubEntry struct {
	page api.HubPage
	at   time.Time
}

func (c *hubCache) get(key string) (api.HubPage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.rows[key]
	return e.page, ok && time.Since(e.at) < hubTTL
}

func (c *hubCache) put(key string, p api.HubPage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rows == nil || len(c.rows) >= 500 {
		c.rows = map[string]hubEntry{}
	}
	c.rows[key] = hubEntry{p, time.Now()}
}

// 平台的模型类型对应各上游的任务名，只取最常用的。能看图的对话模型在上游单独归一类。
var hubTasks = map[api.ModelSource]map[string][]string{
	api.SourceHuggingFace: {"chat": {"text-generation", "image-text-to-text"}, "embedding": {"feature-extraction"}, "rerank": {"text-ranking"}, "asr": {"automatic-speech-recognition"}, "tts": {"text-to-speech"}, "image": {"text-to-image", "image-to-image"}},
	api.SourceModelScope:  {"chat": {"text-generation", "image-text-to-text"}, "embedding": {"feature-extraction"}, "rerank": {"text-ranking"}, "asr": {"auto-speech-recognition"}, "tts": {"text-to-speech"}, "image": {"text-to-image-synthesis", "image-to-image"}},
}

// visionTask 是上游给看图对话模型标的任务名。
const visionTask = "image-text-to-text"

// SearchHub 搜索上游的模型仓库。只查询，不存放。
func (s *Server) SearchHub(w http.ResponseWriter, r *http.Request, q api.SearchHubParams) {
	out, err := func() (api.HubPage, error) {
		page, err := s.searchHub(r.Context(), q)
		if err != nil {
			return page, err
		}
		world, err := s.loadWorld(r.Context(), s.db)
		if err != nil {
			return page, err
		}
		s.fitAll(world, page.Items)
		return page, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

// searchHub 返回上游的一页结果，还没有填 Fit。返回的切片可以随意修改。
func (s *Server) searchHub(ctx context.Context, q api.SearchHubParams) (api.HubPage, error) {
	q.Source, q.Q, q.Owner = cmp.Or(q.Source, api.SourceModelScope), strings.TrimSpace(q.Q), strings.TrimSpace(q.Owner)
	q.Page = max(q.Page, 1)
	switch {
	case q.Source != api.SourceHuggingFace && q.Source != api.SourceModelScope:
		return api.HubPage{}, invalid("source 应为 huggingface 或 modelscope")
	case q.Type != "" && hubTasks[q.Source][q.Type] == nil:
		return api.HubPage{}, invalid("type 应为 chat、embedding、rerank、asr、tts 或 image")
	case q.Page > hubMaxPage:
		return api.HubPage{}, invalid("最多翻到第 %d 页，请换个更具体的词", hubMaxPage)
	}
	env, _ := s.effective(nil, nil)
	src, err := s.modelSource(ctx, api.ModelRef{Source: q.Source}, env)
	if err != nil {
		return api.HubPage{}, err
	}
	src.token = "" // 平台的令牌可能看得到私有仓库，不能让所有人都搜到
	key := strings.Join([]string{src.endpoint, string(q.Source), q.Q, q.Owner, q.Type, q.Sort, strconv.Itoa(q.Page)}, "\n")
	page, ok := s.hubPages.get(key)
	if !ok {
		ctx, cancel := context.WithTimeout(ctx, hubTimeout)
		defer cancel()
		if page, err = s.searchTasks(ctx, src, q); err != nil {
			return api.HubPage{}, explainSearch(q.Source, src, err)
		}
		s.hubPages.put(key, page)
	}
	page.Items = append([]api.HubModel{}, page.Items...)
	return page, nil
}

// searchTasks 逐个任务名去查，合成一页：上游一次只能按一个任务名筛选。
// 每个任务各取一页的一部分，所以按下载量或时间排序时，只在一页之内严格有序。
func (s *Server) searchTasks(ctx context.Context, src source, q api.SearchHubParams) (api.HubPage, error) {
	search := s.searchHF
	if q.Source == api.SourceModelScope {
		search = s.searchMS
	}
	tasks := hubTasks[q.Source][q.Type]
	if len(tasks) < 2 {
		return search(ctx, src, q, strings.Join(tasks, ""), hubPageSize)
	}
	pages := make([]api.HubPage, len(tasks))
	g, ctx := errgroup.WithContext(ctx)
	for i, task := range tasks {
		g.Go(func() (err error) {
			pages[i], err = search(ctx, src, q, task, hubPageSize/len(tasks))
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return api.HubPage{}, err
	}
	return mergePages(pages, q.Sort), nil
}

// mergePages 把几个任务的结果交错排列，去掉重复的；指定了排序时再按它排。
func mergePages(pages []api.HubPage, sort string) api.HubPage {
	out := api.HubPage{Items: []api.HubModel{}}
	longest := 0
	for _, p := range pages {
		longest = max(longest, len(p.Items))
		out.More = out.More || p.More
		if p.Total < 0 || out.Total < 0 {
			out.Total = -1
		} else {
			out.Total += p.Total
		}
	}
	seen := map[string]bool{}
	for i := range longest {
		for _, p := range pages {
			if i < len(p.Items) && !seen[p.Items[i].Id] {
				seen[p.Items[i].Id] = true
				out.Items = append(out.Items, p.Items[i])
			}
		}
	}
	switch sort {
	case "downloads":
		slices.SortStableFunc(out.Items, func(a, b api.HubModel) int { return cmp.Compare(b.Downloads, a.Downloads) })
	case "updated":
		slices.SortStableFunc(out.Items, func(a, b api.HubModel) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	}
	return out
}

func explainSearch(kind api.ModelSource, src source, err error) error {
	other := "ModelScope"
	if kind == api.SourceModelScope {
		other = "Hugging Face"
	}
	why := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		why = "超时"
	}
	return &apiError{http.StatusBadGateway, "unavailable", fmt.Sprintf("控制面无法搜索 %s：%s。可以换成 %s，或直接填写仓库名部署", src.endpoint, why, other)}
}

func (s *Server) searchMS(ctx context.Context, src source, q api.SearchHubParams, task string, size int) (api.HubPage, error) {
	v := url.Values{"page_size": {strconv.Itoa(size)}, "page_number": {strconv.Itoa(q.Page)}}
	if q.Q != "" {
		v.Set("search", q.Q)
	}
	if q.Owner != "" {
		v.Set("owner", q.Owner)
	}
	if task != "" {
		v.Set("filter.task", task)
	}
	if x := map[string]string{"downloads": "downloads", "updated": "last_modified"}[q.Sort]; x != "" {
		v.Set("sort", x)
	}
	var d struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Models []struct {
				ID          string    `json:"id"`
				DisplayName string    `json:"display_name"`
				Description string    `json:"description"`
				Downloads   int64     `json:"downloads"`
				Likes       int64     `json:"likes"`
				License     string    `json:"license"`
				Tasks       []string  `json:"tasks"`
				Modified    time.Time `json:"last_modified"`
				Size        int64     `json:"file_size"`
				Params      int64     `json:"params"`
				Tags        []string  `json:"tags"`
				Gated       bool      `json:"gated"`
			} `json:"models"`
			Total int64 `json:"total_count"`
		} `json:"data"`
	}
	if err := s.fetch(ctx, src, "/openapi/v1/models?"+v.Encode(), &d); err != nil {
		return api.HubPage{}, err
	}
	if !d.Success {
		return api.HubPage{}, errors.New(cmp.Or(d.Message, "上游没有返回结果"))
	}
	out := api.HubPage{Items: []api.HubModel{}, Total: d.Data.Total, More: int64(q.Page*size) < d.Data.Total && q.Page < hubMaxPage}
	for _, m := range d.Data.Models {
		gguf, pipeline := false, false
		x := api.HubModel{Source: q.Source, Id: m.ID, Title: m.DisplayName, Description: m.Description, Downloads: m.Downloads, Likes: m.Likes, License: m.License, UpdatedAt: m.Modified, SizeBytes: m.Size, Params: m.Params, Gated: m.Gated}
		for _, t := range m.Tasks {
			if x.Type == "" {
				x.Type = string(taskTypes[t])
			}
			x.Vision = x.Vision || t == visionTask
		}
		for _, t := range m.Tags {
			x.Safetensors = x.Safetensors || t == "library:safetensors"
			gguf = gguf || t == "library:gguf"
			pipeline = pipeline || t == "library:diffusers"
		}
		if x.Type == "image" && !pipeline {
			x.Notice = notPipeline
		}
		if gguf && !x.Safetensors {
			x.Fit = ggufFit
		}
		out.Items = append(out.Items, x)
	}
	return out, nil
}

func (s *Server) searchHF(ctx context.Context, src source, q api.SearchHubParams, task string, size int) (api.HubPage, error) {
	// 上游按游标翻页，没有页码；多取一条用来判断还有没有下一页。
	const maxRows = 500
	limit := min(q.Page*size+1, maxRows)
	v := url.Values{"limit": {strconv.Itoa(limit)}, "direction": {"-1"}, "sort": {"trendingScore"}, "expand[]": {"safetensors", "downloads", "likes", "pipeline_tag", "gated", "lastModified", "tags"}}
	if x := map[string]string{"downloads": "downloads", "updated": "lastModified"}[q.Sort]; x != "" {
		v.Set("sort", x)
	} else if q.Q != "" {
		v.Set("sort", "downloads")
	}
	if q.Q != "" {
		v.Set("search", q.Q)
	}
	if q.Owner != "" {
		v.Set("author", q.Owner)
	}
	if task != "" {
		v.Set("pipeline_tag", task)
	}
	var d []struct {
		ID          string    `json:"id"`
		Gated       any       `json:"gated"` // false，或 "auto"、"manual"
		Modified    time.Time `json:"lastModified"`
		Likes       int64     `json:"likes"`
		Downloads   int64     `json:"downloads"`
		Pipeline    string    `json:"pipeline_tag"`
		Tags        []string  `json:"tags"`
		Safetensors struct {
			Total int64 `json:"total"`
			Size  int64 `json:"totalFileSize"`
		} `json:"safetensors"`
	}
	path := "/api/models?" + v.Encode()
	err := s.fetch(ctx, src, path, &d)
	var se *sourceError
	if errors.As(err, &se) && se.status >= 500 { // 镜像站偶尔返回 502，再试一次就好
		err = s.fetch(ctx, src, path, &d)
	}
	if err != nil {
		return api.HubPage{}, err
	}
	from, to := min((q.Page-1)*size, len(d)), min(q.Page*size, len(d))
	out := api.HubPage{Items: []api.HubModel{}, Total: -1, More: len(d) > to && to < maxRows-1}
	if !out.More && len(d) < limit {
		out.Total = int64(len(d))
	}
	for _, m := range d[from:to] {
		x := api.HubModel{Source: q.Source, Id: m.ID, Type: string(taskTypes[m.Pipeline]), Vision: m.Pipeline == visionTask, Downloads: m.Downloads, Likes: m.Likes, UpdatedAt: m.Modified, SizeBytes: m.Safetensors.Size, Params: m.Safetensors.Total, Safetensors: m.Safetensors.Total > 0}
		x.Gated = m.Gated != nil && m.Gated != false
		if x.Type == "image" && !slices.Contains(m.Tags, "diffusers") {
			x.Notice = notPipeline
		}
		for _, t := range m.Tags {
			if l, ok := strings.CutPrefix(t, "license:"); ok {
				x.License = l
			}
			if t == "gguf" && !x.Safetensors {
				x.Fit = ggufFit
			}
		}
		out.Items = append(out.Items, x)
	}
	return out, nil
}

// GGUF 仓库通常放着多种量化，总大小说明不了要用多少显存。搜索时先填好，后面不再算。
var ggufFit = api.HubFit{State: api.FitUnknown, Text: "只有 GGUF 权重，含多种量化，算不出"}

// hubFit 判断搜索结果放不放得下。上游给的可能是整个仓库的大小，几种格式的权重会重复算；
// 按参数量算可能放得下时，不说放不下。
func hubFit(m *api.HubModel, cards []card) api.HubFit {
	if m.Fit.State != "" {
		return m.Fit
	}
	if m.Type == "image" {
		return imageFit(m.SizeBytes, cards)
	}
	f := fit(m.SizeBytes, m.Vision, cards)
	if least := m.Params * 2; f.State == api.FitNone && least > 0 && least < m.SizeBytes && fit(least, m.Vision, cards).State != api.FitNone {
		return api.HubFit{State: api.FitUnknown, Text: "仓库里可能有几份重复的权重，点开后按权重细算"}
	}
	return f
}

// fitAll 填上放不放得下和匹配到的配方。
func (s *Server) fitAll(w *World, items []api.HubModel) {
	cards := w.cards(Request{})
	for i := range items {
		m := &items[i]
		m.Fit = hubFit(m, cards)
		if m.Type == "" || m.Type == "chat" || m.Type == "image" {
			if r := catalog.MatchRecipe(s.catalog.Load().recipes, m.Id, ""); r != nil {
				m.Recipe = r.Title
			}
		}
	}
}
