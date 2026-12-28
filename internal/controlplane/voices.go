// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 参考音频是个人信息：加密保存，只有运维和管理员能下载，每次下载都记审计日志。

const (
	maxVoiceAudio  = 10 << 20
	maxVoiceFields = 64 << 10
)

type voice struct {
	ID          string     `db:"id"`
	Name        string     `db:"name"`
	Project     string     `db:"project"`
	Consent     string     `db:"consent"`
	RefText     []byte     `db:"ref_text"`
	Description string     `db:"description"`
	Services    []string   `db:"services"`
	ContentType string     `db:"content_type"`
	Size        int64      `db:"size_bytes"`
	UploadedBy  string     `db:"uploaded_by"`
	CreatedAt   time.Time  `db:"created_at"`
	Requests    int64      `db:"requests"`
	LastUsedAt  *time.Time `db:"last_used_at"`
}

const voiceQuery = `SELECT v.*, coalesce(u.requests,0)::bigint AS requests, u.last_used_at FROM voices v
	LEFT JOIN (SELECT voice_id, sum(requests) AS requests, max(last_used_at) AS last_used_at FROM voice_usage GROUP BY voice_id) u ON u.voice_id=v.id`

func audioLabel(id string) string { return "voice/" + id }
func textLabel(id string) string  { return "voice-text/" + id }

func (s *Server) voiceView(ctx context.Context, v *voice) (api.Voice, error) {
	out := api.Voice{Name: v.Name, Project: v.Project, Consent: v.Consent, Description: v.Description, Services: v.Services, ContentType: v.ContentType, SizeBytes: v.Size,
		UploadedBy: v.UploadedBy, CreatedAt: v.CreatedAt, Requests: v.Requests, LastUsedAt: v.LastUsedAt}
	if u := auditOf(ctx).user; u != nil && allowed(u.Role, api.RoleOperator) {
		t, err := s.box.Open(textLabel(v.ID), v.RefText)
		if err != nil {
			return out, err
		}
		out.Text = t
	}
	return out, nil
}

// audioType 按文件开头判断格式，不相信文件名和请求头。
func audioType(b []byte) string {
	has := func(at int, s string) bool { return len(b) >= at+len(s) && string(b[at:at+len(s)]) == s }
	switch {
	case has(0, "RIFF") && has(8, "WAVE"):
		return "audio/wav"
	case has(0, "fLaC"):
		return "audio/flac"
	case has(0, "OggS"):
		return "audio/ogg"
	case has(0, "\x1a\x45\xdf\xa3"):
		return "audio/webm"
	case has(4, "ftyp"):
		return "audio/mp4"
	case has(0, "ID3"):
		return "audio/mpeg"
	case len(b) > 1 && b[0] == 0xff && b[1]&0xf6 == 0xf0:
		return "audio/aac"
	case len(b) > 1 && b[0] == 0xff && b[1]&0xe0 == 0xe0:
		return "audio/mpeg"
	}
	return ""
}

func checkVoiceName(name string) error {
	bad := strings.IndexFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '.'
	})
	if name == "" || len(name) > 64 || bad >= 0 || strings.HasPrefix(name, ".") {
		return invalid("音色名只能用字母、数字、汉字和 - _ .，不能以 . 开头，最长 64 字节")
	}
	return nil
}

// readVoice 读取上传的表单。
func readVoice(w http.ResponseWriter, r *http.Request) (map[string]string, []byte, error) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Minute))
	r.Body = http.MaxBytesReader(w, r.Body, maxVoiceAudio+4*maxVoiceFields)
	form, err := r.MultipartReader()
	if err != nil {
		return nil, nil, invalid("请用 multipart/form-data 上传")
	}
	fields, audio := map[string]string{}, []byte(nil)
	for {
		p, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			return fields, audio, nil
		}
		if err != nil {
			return nil, nil, invalid("读取上传内容失败：%v。音频最大 %d MB", err, maxVoiceAudio>>20)
		}
		limit := int64(maxVoiceFields)
		if p.FormName() == "audio" {
			limit = maxVoiceAudio
		}
		b, err := io.ReadAll(io.LimitReader(p, limit+1))
		if err != nil {
			return nil, nil, invalid("读取上传内容失败：%v", err)
		}
		if int64(len(b)) > limit {
			return nil, nil, invalid("%s 超过上限 %d KB", p.FormName(), limit>>10)
		}
		switch n := p.FormName(); n {
		case "audio":
			audio = b
		case "name", "consent", "text", "description", "services", "project":
			fields[n] = strings.TrimSpace(string(b))
		default:
			return nil, nil, invalid("不认识的字段 %s", n)
		}
	}
}

// UploadVoice 上传音色。同名时替换：标识随之改变，网关会重新注册。
func (s *Server) UploadVoice(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.Voice, error) {
		ctx := r.Context()
		f, audio, err := readVoice(w, r)
		if err != nil {
			return api.Voice{}, err
		}
		if err := checkVoiceName(f["name"]); err != nil {
			return api.Voice{}, err
		}
		kind := audioType(audio)
		switch {
		case f["consent"] == "":
			return api.Voice{}, invalid("请填写授权说明 consent：谁在什么时候同意使用这段声音")
		case len(audio) == 0:
			return api.Voice{}, invalid("请上传参考音频 audio")
		case kind == "":
			return api.Voice{}, invalid("认不出音频格式。支持 wav、mp3、flac、ogg、aac、webm、mp4")
		}
		auditOf(ctx).object, auditOf(ctx).detail = "voice/"+f["name"], fmt.Sprintf("%s，%d 字节", kind, len(audio))
		services := []string{}
		for n := range strings.SplitSeq(f["services"], ",") {
			if n = strings.TrimSpace(n); n != "" && !slices.Contains(services, n) {
				services = append(services, n)
			}
		}
		id := wire.ReplicaID()
		// 先登记为待清理，存好并写库之后再取消登记；中途失败时文件会被清掉。
		if _, err := s.db.Exec(ctx, `INSERT INTO voice_trash (id) VALUES ($1)`, id); err != nil {
			return api.Voice{}, err
		}
		if err := s.voices.Put(ctx, id, s.box.Seal(audioLabel(id), string(audio))); err != nil {
			slog.Error("保存音色失败", "err", err)
			return api.Voice{}, &apiError{http.StatusServiceUnavailable, "unavailable", "音色存储暂时不可用，请稍后重试；仍失败时查看控制面日志"}
		}
		err = s.db.Tx(ctx, func(tx pgx.Tx) error {
			old, err := store.One[voice](ctx, tx, `SELECT *, 0::bigint AS requests, NULL::timestamptz AS last_used_at FROM voices WHERE lower(name)=lower($1) FOR UPDATE`, f["name"])
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			project, err := resolveProject(ctx, tx, f["project"], old.Project)
			if err != nil {
				return err
			}
			var bad []string
			if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(n), '{}') FROM unnest($1::text[]) n WHERE NOT EXISTS (SELECT 1 FROM services WHERE name=n AND project=$2)`, services, project).Scan(&bad); err != nil {
				return err
			}
			if len(bad) > 0 {
				return invalid("项目 %s 里没有服务 %s", project, strings.Join(bad, "、"))
			}
			if old.ID != "" {
				if err := trashVoice(ctx, tx, old.ID); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO voices (id, name, project, consent, ref_text, description, services, content_type, size_bytes, uploaded_by) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				id, f["name"], project, f["consent"], s.box.Seal(textLabel(id), f["text"]), f["description"], services, kind, len(audio), actor(ctx)); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `DELETE FROM voice_trash WHERE id=$1`, id)
			return err
		})
		if err != nil {
			// 没有存成功的声音不留着。
			bg := context.WithoutCancel(ctx)
			if _, e := s.db.Exec(bg, `UPDATE voice_trash SET time=now()-interval '1 day' WHERE id=$1`, id); e == nil {
				s.purgeVoices(bg)
			}
			return api.Voice{}, err
		}
		s.emit(ctx, api.LevelInfo, "voice/"+f["name"], "VoiceUploaded", actor(ctx)+" 上传了音色 "+f["name"])
		s.purgeVoices(ctx)
		s.wake()
		return s.oneVoice(ctx, f["name"])
	}()
	reply(w, r, http.StatusCreated, out, err)
}

// trashVoice 删除记录，并登记马上清理文件。
func trashVoice(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM voices WHERE id=$1`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO voice_trash (id, time) VALUES ($1, now()-interval '1 day') ON CONFLICT DO NOTHING`, id)
	return err
}

// purgeVoices 删除不再需要的音频。失败的留到下一次。
func (s *Server) purgeVoices(ctx context.Context) {
	rows, err := s.db.Query(ctx, `SELECT id FROM voice_trash WHERE time<now()-interval '15 minutes' LIMIT 1000`)
	if err != nil {
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, id := range ids {
		if err := s.voices.Delete(ctx, id); err != nil {
			slog.Error("删除音色的音频失败，稍后重试", "voice", id, "err", err)
			continue
		}
		_, _ = s.db.Exec(ctx, `DELETE FROM voice_trash WHERE id=$1`, id)
	}
}

func (s *Server) oneVoice(ctx context.Context, name string) (api.Voice, error) {
	v, err := store.One[voice](ctx, s.db, voiceQuery+` WHERE lower(v.name)=lower($1)`, name)
	if err != nil {
		return api.Voice{}, orNotFound(err, "音色", name)
	}
	out, err := s.voiceView(ctx, &v)
	if err != nil {
		return out, err
	}
	type use struct {
		Key      string    `db:"key_id"`
		Name     string    `db:"key_name"`
		Person   string    `db:"person"`
		Requests int64     `db:"requests"`
		Last     time.Time `db:"last_used_at"`
	}
	us, err := store.Many[use](ctx, s.db, `SELECT u.key_id, coalesce(k.name,'') AS key_name, coalesce(k.person,'') AS person, u.requests, u.last_used_at FROM voice_usage u LEFT JOIN api_keys k ON k.id=u.key_id WHERE u.voice_id=$1 ORDER BY u.last_used_at DESC LIMIT 1000`, v.ID)
	for _, u := range us {
		title, person := keyTitle(u.Key, u.Name, u.Person)
		if person != "" {
			title += "（" + person + "）"
		}
		u.Name = title
		out.Usage = append(out.Usage, api.VoiceUsage{KeyId: u.Key, KeyName: u.Name, Requests: u.Requests, LastUsedAt: u.Last})
	}
	return out, err
}

// ListVoices 列出音色。
func (s *Server) ListVoices(w http.ResponseWriter, r *http.Request) {
	vs, err := store.Many[voice](r.Context(), s.db, voiceQuery+` WHERE $1::text[] IS NULL OR v.project=ANY($1) ORDER BY v.name`, scopeOf(r.Context()))
	out := make([]api.Voice, 0, len(vs))
	for i := range vs {
		x, e := s.voiceView(r.Context(), &vs[i])
		if plainUser(r.Context()) != nil { // 使用者只用来在体验页里选
			x = api.Voice{Name: x.Name, Project: x.Project, Description: x.Description, Services: x.Services, CreatedAt: x.CreatedAt}
		}
		out, err = append(out, x), errors.Join(err, e)
	}
	reply(w, r, http.StatusOK, out, err)
}

// GetVoice 查看一个音色和谁用过它。
func (s *Server) GetVoice(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.oneVoice(r.Context(), name)
	reply(w, r, http.StatusOK, out, err)
}

// DeleteVoice 删除音色。网关随后从各副本里清掉它。
func (s *Server) DeleteVoice(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	auditOf(ctx).object = "voice/" + name
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `SELECT id FROM voices WHERE lower(name)=lower($1) FOR UPDATE`, name).Scan(&id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return notFound("音色", name)
			}
			return err
		}
		return trashVoice(ctx, tx, id)
	})
	if err == nil {
		s.emit(ctx, api.LevelInfo, "voice/"+name, "VoiceDeleted", actor(ctx)+" 删除了音色 "+name)
		s.purgeVoices(ctx)
		s.wake()
	}
	noContent(w, r, err)
}

// GetVoiceAudio 下载参考音频。读取操作一般不记审计，这里例外。
func (s *Server) GetVoiceAudio(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	auditOf(ctx).object = "voice/" + name
	v, err := store.One[voice](ctx, s.db, voiceQuery+` WHERE lower(v.name)=lower($1)`, name)
	var audio []byte
	if err = orNotFound(err, "音色", name); err == nil {
		audio, err = s.voiceAudio(ctx, v.ID)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.audit(r, "GET /voices/{name}/audio", auditOf(ctx), http.StatusOK)
	h := w.Header()
	h.Set("Content-Type", v.ContentType)
	h.Set("Content-Disposition", "attachment")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, bytes.NewReader(audio))
}

func (s *Server) voiceAudio(ctx context.Context, id string) ([]byte, error) {
	b, err := s.voices.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("读取音色 %s 的音频失败：%w", id, err)
	}
	p, err := s.box.Open(audioLabel(id), b)
	return []byte(p), err
}

// GetVoice 把参考音频交给网关。
func (h *gatewayHub) GetVoice(ctx context.Context, in *pb.VoiceRequest) (*pb.VoiceContent, error) {
	if h.s.term() == nil {
		return nil, errNotLeader
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if subtle.ConstantTimeCompare([]byte(strings.Join(md.Get("authorization"), "")), []byte("Bearer "+h.s.gatewayToken)) != 1 {
		return nil, status.Error(codes.Unauthenticated, "网关令牌不正确")
	}
	v, err := store.One[voice](ctx, h.s.db, voiceQuery+` WHERE v.id=$1`, in.Id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "音色已删除或已替换")
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, "数据库不可用")
	}
	audio, err := h.s.voiceAudio(ctx, v.ID)
	if err != nil {
		slog.Error("网关取音色失败", "err", err)
		return nil, status.Error(codes.Unavailable, "音色存储不可用")
	}
	text, err := h.s.box.Open(textLabel(v.ID), v.RefText)
	if err != nil {
		return nil, status.Error(codes.Internal, "音色解密失败")
	}
	return &pb.VoiceContent{Audio: audio, ContentType: v.ContentType, Consent: v.Consent, Text: text}, nil
}

// snapshotVoices 列出网关要认识的音色。没有限定服务时，可以在同一个项目的全部服务里用。
func (s *Server) snapshotVoices(ctx context.Context, svcs []service) ([]*pb.GwVoice, error) {
	vs, err := store.Many[voice](ctx, s.db, `SELECT *, 0::bigint AS requests, NULL::timestamptz AS last_used_at FROM voices ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var out []*pb.GwVoice
	for _, v := range vs {
		g := &pb.GwVoice{Id: v.ID, Name: v.Name}
		for _, x := range svcs {
			if x.Project == v.Project && (len(v.Services) == 0 || slices.Contains(v.Services, x.Name)) {
				g.Services = append(g.Services, x.Name)
			}
		}
		if len(g.Services) == 0 {
			g.Services = []string{noService}
		}
		out = append(out, g)
	}
	return out, nil
}

// voiceUse 是一批用量里某个密钥使用某个音色的次数。
type voiceUse struct{ voice, key string }

// queueVoices 记录谁用过哪个音色。
func queueVoices(b *pgx.Batch, in []*pb.RequestRecord) {
	n, last := map[voiceUse]int64{}, map[voiceUse]int64{}
	for _, r := range in {
		if r.Voice != "" && !failed(r.Status) {
			k := voiceUse{r.Voice, r.KeyId}
			n[k]++
			last[k] = max(last[k], r.UnixMs)
		}
	}
	order := slices.SortedFunc(maps.Keys(n), func(x, y voiceUse) int { return cmp.Or(cmp.Compare(x.voice, y.voice), cmp.Compare(x.key, y.key)) })
	for _, k := range order { // 顺序固定，原因同 saveUsage
		b.Queue(`INSERT INTO voice_usage AS u (voice_id, voice_name, key_id, requests, last_used_at) VALUES ($1, coalesce((SELECT name FROM voices WHERE id=$1),''), $2, $3, least(now(), $4))
			ON CONFLICT (voice_id, key_id) DO UPDATE SET requests=u.requests+excluded.requests, last_used_at=greatest(u.last_used_at, excluded.last_used_at)`, k.voice, k.key, n[k], time.UnixMilli(last[k]))
	}
}
