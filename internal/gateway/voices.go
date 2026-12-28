// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

// 平台的音色存在控制面，引擎里只是一份副本。网关在第一次用到时注册，引擎重启后自动补上，平台删除后从引擎清掉。

const (
	// voicePrefix 加在引擎里的音色名前面，和引擎自带的、用户直接上传的区分开。
	voicePrefix    = "yh-"
	voiceTimeout   = time.Minute
	voiceSweep     = time.Minute
	maxVoiceAnswer = 4 << 20
)

func engineVoice(id string) string { return voicePrefix + strings.ToLower(id) }

// voiceSpot 是某个副本的一次启动。引擎密钥每次启动都不同，重启后自然成为新的一项。
type voiceSpot struct{ addr, key string }

type voiceState struct {
	mu     sync.Mutex // 同一个副本一次只注册一个，也避免重复注册
	listed bool
	known  map[string]bool
}

type voiceBook struct {
	transport http.RoundTripper
	fetch     func(ctx context.Context, id string) (*pb.VoiceContent, error)

	mu    sync.Mutex
	spots map[voiceSpot]*voiceState
	odd   map[voiceSpot]map[string]bool // 上一轮清理时不认识的音色
}

func newVoiceBook(t http.RoundTripper) *voiceBook {
	return &voiceBook{transport: t, spots: map[voiceSpot]*voiceState{}, odd: map[voiceSpot]map[string]bool{},
		fetch: func(context.Context, string) (*pb.VoiceContent, error) { return nil, errNotConnected }}
}

func (v *voiceBook) state(l *lease) *voiceState {
	v.mu.Lock()
	defer v.mu.Unlock()
	k := voiceSpot{l.addr, l.engineKey}
	s := v.spots[k]
	if s == nil {
		s = &voiceState{known: map[string]bool{}}
		v.spots[k] = s
	}
	return s
}

// unreachable 是连不上副本，和副本不接受区分开。
type unreachable struct{ error }

func (u unreachable) Unwrap() error { return u.error }

// ensure 确认副本里有这个音色，没有就注册。error 不为空表示连不上，应换一个副本。
func (v *voiceBook) ensure(ctx context.Context, l *lease, id string) (*apiError, error) {
	if l.voices == nil {
		return &apiError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "voice_not_supported", text: "部署 " + l.deployment + " 的引擎不支持上传的音色。请换用支持它的服务，或使用引擎自带的音色"}, nil
	}
	s := v.state(l)
	s.mu.Lock()
	defer s.mu.Unlock()
	name := engineVoice(id)
	if s.known[name] {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, voiceTimeout)
	defer cancel()
	if !s.listed {
		// 网关重启过，或其他网关已经注册过。
		known, err := v.list(ctx, voiceSpot{l.addr, l.engineKey}, l.voices)
		if err == nil {
			s.known, s.listed = known, true
			if known[name] {
				return nil, nil
			}
		}
		if errors.As(err, &unreachable{}) {
			return nil, err
		}
	}
	return v.register(ctx, l, s, id)
}

func (v *voiceBook) register(ctx context.Context, l *lease, s *voiceState, id string) (*apiError, error) {
	c, err := v.fetch(ctx, id)
	if err != nil {
		slog.Warn("取音色失败", "voice", id, "error", err)
		return unavailable("voice_unavailable", "暂时取不到这个音色的参考音频。请稍后重试；一直失败时请检查网关与控制面的连接和音色存储"), nil
	}
	if err := v.upload(ctx, l, engineVoice(id), c); err != nil {
		slog.Warn("向副本注册音色失败", "voice", id, "deployment", l.deployment, "replica", l.index, "error", err)
		if errors.As(err, &unreachable{}) {
			return nil, err
		}
		return &apiError{status: http.StatusBadGateway, typ: "server_error", code: "voice_register_failed", text: "副本没有接受这个音色：" + err.Error()}, nil
	}
	s.known[engineVoice(id)] = true
	slog.Info("已向副本注册音色", "voice", id, "deployment", l.deployment, "replica", l.index)
	return nil, nil
}

// restore 在引擎说请求有问题时，检查是不是音色丢了；是就补上并返回真。
func (v *voiceBook) restore(ctx context.Context, l *lease, id string) bool {
	s := v.state(l)
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, voiceTimeout)
	defer cancel()
	known, err := v.list(ctx, voiceSpot{l.addr, l.engineKey}, l.voices)
	if err != nil {
		return false
	}
	s.known, s.listed = known, true
	if known[engineVoice(id)] {
		return false
	}
	e, err := v.register(ctx, l, s, id)
	return e == nil && err == nil
}

func (v *voiceBook) call(ctx context.Context, spot voiceSpot, method, path, kind string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+spot.addr+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+spot.key)
	if kind != "" {
		req.Header.Set("Content-Type", kind)
	}
	resp, err := v.transport.RoundTrip(req)
	if err != nil {
		return nil, unreachable{err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxVoiceAnswer))
	if err == nil && resp.StatusCode/100 != 2 {
		err = fmt.Errorf("HTTP %d %s", resp.StatusCode, b[:min(len(b), 300)])
	}
	return b, err
}

// list 列出引擎里由平台注册的音色。
func (v *voiceBook) list(ctx context.Context, spot voiceSpot, a *pb.GwVoiceApi) (map[string]bool, error) {
	b, err := v.call(ctx, spot, http.MethodGet, a.Path, "", nil)
	if err != nil {
		return nil, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if raw, ok := all[a.List]; ok {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
	}
	out := map[string]bool{}
	for _, x := range items {
		var o struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(x, &o) != nil {
			_ = json.Unmarshal(x, &o.Name)
		}
		if strings.HasPrefix(o.Name, voicePrefix) {
			out[o.Name] = true
		}
	}
	return out, nil
}

func (v *voiceBook) upload(ctx context.Context, l *lease, name string, c *pb.VoiceContent) error {
	var b bytes.Buffer
	f := multipart.NewWriter(&b)
	for _, x := range [][2]string{{l.voices.NameField, name}, {l.voices.ConsentField, c.Consent}, {l.voices.TextField, c.Text}} {
		if x[0] != "" && x[1] != "" {
			_ = f.WriteField(x[0], x[1])
		}
	}
	ext := "wav"
	if _, sub, ok := strings.Cut(c.ContentType, "/"); ok {
		ext = strings.TrimPrefix(sub, "x-")
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": l.voices.AudioField, "filename": name + "." + ext}))
	h.Set("Content-Type", c.ContentType)
	w, err := f.CreatePart(h)
	if err != nil {
		return err
	}
	_, _ = w.Write(c.Audio)
	_ = f.Close()
	_, err = v.call(ctx, voiceSpot{l.addr, l.engineKey}, http.MethodPost, l.voices.Path, f.FormDataContentType(), &b)
	return err
}

// watchVoices 定期从引擎里清掉平台已经删除的音色。只在连着控制面时做，配置可能过时的时候不删。
func (p *Proxy) watchVoices(ctx context.Context, every time.Duration, connected func() bool) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if connected() {
				p.sweepVoices(ctx)
			}
		}
	}
}

func (p *Proxy) sweepVoices(ctx context.Context) {
	v, wanted := p.voices, map[string]bool{}
	for _, x := range p.cfg.Load().voices {
		wanted[engineVoice(x.Id)] = true
	}
	type job struct {
		spot voiceSpot
		api  *pb.GwVoiceApi
	}
	var jobs []job
	live := map[voiceSpot]bool{}
	p.bal.mu.Lock()
	for _, r := range p.bal.replicas {
		if r.voices != nil && !r.removed {
			for i, a := range r.endpoints {
				k := voiceSpot{a, r.engineKeys[i]}
				live[k] = true
				jobs = append(jobs, job{k, r.voices})
			}
		}
	}
	p.bal.mu.Unlock()
	v.mu.Lock()
	for k := range v.spots {
		if !live[k] {
			delete(v.spots, k)
			delete(v.odd, k)
		}
	}
	v.mu.Unlock()
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Go(func() { v.sweep(ctx, j.spot, j.api, wanted) })
	}
	wg.Wait()
}

// sweep 清理一个副本。连续两轮都不认识才删，避免删掉其他网关刚按新配置注册的音色。
func (v *voiceBook) sweep(ctx context.Context, spot voiceSpot, a *pb.GwVoiceApi, wanted map[string]bool) {
	ctx, cancel := context.WithTimeout(ctx, voiceTimeout/2)
	defer cancel()
	known, err := v.list(ctx, spot, a)
	if err != nil {
		return
	}
	v.mu.Lock()
	before, now := v.odd[spot], map[string]bool{}
	v.odd[spot] = now
	s := v.spots[spot]
	v.mu.Unlock()
	for name := range known {
		if wanted[name] {
			continue
		}
		if !before[name] {
			v.mu.Lock()
			now[name] = true
			v.mu.Unlock()
			continue
		}
		if _, err := v.call(ctx, spot, http.MethodDelete, a.Path+"/"+url.PathEscape(name), "", nil); err != nil {
			slog.Warn("从副本删除音色失败，稍后重试", "voice", name, "address", spot.addr, "error", err)
			v.mu.Lock()
			now[name] = true
			v.mu.Unlock()
			continue
		}
		slog.Info("已从副本删除音色", "voice", name, "address", spot.addr)
		if s != nil {
			s.mu.Lock()
			delete(s.known, name)
			s.mu.Unlock()
		}
	}
}
