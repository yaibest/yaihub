// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// layer 是一层环境配置。
type layer struct {
	name string
	env  api.EnvSettings
}

// defaultEnv 是平台默认值。
func defaultEnv() api.EnvSettings {
	one := 1
	return api.EnvSettings{CacheHighWatermark: 85, CacheLowWatermark: 75, StandbyCaches: &one, ReplicaPorts: "20000-24999", DistPorts: "25000-29999"}
}

// mergeEnv 逐层覆盖，后面的优先。对象和映射按字段合并，列表和标量整体替换。返回合并结果和每一项的来源。
func mergeEnv(layers ...layer) (api.EnvSettings, []api.EffectiveSetting) {
	merged := map[string]any{}
	source := map[string]string{}
	for _, l := range layers {
		var m map[string]any
		_ = json.Unmarshal(store.JSON(l.env), &m)
		overlay(merged, m, "", l.name, source)
	}
	var out api.EnvSettings
	_ = json.Unmarshal(store.JSON(merged), &out)
	flat := map[string]string{}
	flatten("", merged, flat)
	var eff []api.EffectiveSetting
	for _, k := range catalog.SortedKeys(flat) {
		eff = append(eff, api.EffectiveSetting{Key: k, Value: flat[k], Source: source[k]})
	}
	return out, eff
}

func overlay(dst, src map[string]any, prefix, name string, source map[string]string) {
	for k, v := range src {
		if m, ok := v.(map[string]any); ok {
			d, ok := dst[k].(map[string]any)
			if !ok {
				d = map[string]any{}
				dst[k] = d
			}
			overlay(d, m, prefix+k+".", name, source)
			continue
		}
		dst[k] = v
		source[prefix+k] = name
	}
}

// flatten 把 JSON 展开成“路径 → 文本”。列表整体作为一项。
func flatten(prefix string, v any, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, y := range x {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flatten(p, y, out)
		}
	case nil:
	case string:
		out[prefix] = x
	default:
		var b bytes.Buffer
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		_ = e.Encode(x)
		out[prefix] = strings.TrimSpace(b.String())
	}
}

// diffFields 列出两个对象之间改了哪些字段。
func diffFields(a, b any) []api.FieldChange {
	x, y := map[string]string{}, map[string]string{}
	for _, p := range []struct {
		v   any
		out map[string]string
	}{{a, x}, {b, y}} {
		var m any
		_ = json.Unmarshal(store.JSON(p.v), &m)
		flatten("", m, p.out)
	}
	keys := map[string]bool{}
	for k := range x {
		keys[k] = true
	}
	for k := range y {
		keys[k] = true
	}
	out := []api.FieldChange{}
	for _, k := range catalog.SortedKeys(keys) {
		if x[k] != y[k] {
			out = append(out, api.FieldChange{Field: k, From: x[k], To: y[k]})
		}
	}
	return out
}

func changeSummary(cs []api.FieldChange) string {
	names := make([]string, len(cs))
	for i, c := range cs {
		names[i] = c.Field
	}
	return "修改了 " + strings.Join(names, "、")
}

func (s *Server) effective(n *Node, spec *api.DeploymentSpec) (api.EnvSettings, []api.EffectiveSetting) {
	ls := []layer{{"default", defaultEnv()}, {"global", s.globalSettings().Env}}
	if n != nil {
		ls = append(ls, layer{"pool", n.PoolSettings}, layer{"node", n.Settings})
	}
	if spec != nil {
		// 部署换了模型源地址却没给令牌时，不能把平台的令牌发给那个地址：写部署的人不一定有权看到它。
		if spec.Settings.Huggingface.Endpoint != "" && spec.Settings.Huggingface.TokenSecret == "" {
			for i := range ls {
				ls[i].env.Huggingface.TokenSecret = ""
			}
		}
		if spec.Settings.Modelscope.Endpoint != "" && spec.Settings.Modelscope.TokenSecret == "" {
			for i := range ls {
				ls[i].env.Modelscope.TokenSecret = ""
			}
		}
		ls = append(ls, layer{"deployment", spec.Settings})
	}
	return mergeEnv(ls...)
}

var nicName = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,63}$`)

// checkEnv 校验一层环境配置，并确认引用的凭据存在、类型正确。
func checkEnv(ctx context.Context, q store.Querier, e api.EnvSettings) error {
	for name, u := range map[string]string{"huggingface.endpoint": e.Huggingface.Endpoint, "modelscope.endpoint": e.Modelscope.Endpoint, "httpProxy": e.HttpProxy, "httpsProxy": e.HttpsProxy, "pipIndex": e.PipIndex} {
		if u == "" {
			continue
		}
		p, err := url.Parse(u)
		if err != nil || p.Host == "" || (p.Scheme != "http" && p.Scheme != "https") {
			return invalid("%s 应为 http:// 或 https:// 开头的地址", name)
		}
		if _, has := p.User.Password(); has {
			return invalid("%s 不能包含密码；请改用不需要密码的地址，或把凭据存到“凭据”里", name)
		}
	}
	hi, lo := e.CacheHighWatermark, e.CacheLowWatermark
	if hi < 0 || hi > 99 || lo < 0 || lo > 99 || (hi > 0 && lo > 0 && lo >= hi) {
		return invalid("缓存水位应在 1–99 之间，且低水位小于高水位")
	}
	for name, p := range map[string]string{"replicaPorts": e.ReplicaPorts, "distPorts": e.DistPorts} {
		if p == "" {
			continue
		}
		a, b, ok := strings.Cut(p, "-")
		x, e1 := strconv.Atoi(a)
		y, e2 := strconv.Atoi(b)
		if !ok || e1 != nil || e2 != nil || x < 1024 || y > 65535 || y-x < 10 {
			return invalid("%s 应为 20000-24999 这样的区间，在 1024–65535 之内", name)
		}
	}
	if e.CommInterface != "" && !nicName.MatchString(e.CommInterface) {
		return invalid("commInterface 应为网卡名，例如 eth1：%q", e.CommInterface)
	}
	for _, d := range e.Rdma.Devices {
		if !nicName.MatchString(d) {
			return invalid("rdma.devices 应为 RDMA 设备名，例如 mlx5_0：%q", d)
		}
	}
	if g := e.Rdma.GidIndex; g != nil && (*g < 0 || *g > 255) {
		return invalid("rdma.gidIndex 应在 0–255 之间")
	}
	if strings.ContainsAny(e.CommTestImage, " \t\n") || strings.HasPrefix(e.CommTestImage, "-") {
		return invalid("commTestImage 应为镜像地址：%q", e.CommTestImage)
	}
	if e.StandbyCaches != nil && *e.StandbyCaches < 0 || e.DownloadLimitMBps < 0 {
		return invalid("standbyCaches 和 downloadLimitMBps 不能是负数")
	}
	for _, d := range e.SharedDirs {
		if !strings.HasPrefix(d, "/") || strings.Contains(d, "..") {
			return invalid("共享目录应为绝对路径：%q", d)
		}
	}
	for _, r := range e.ImageRewrites {
		if r.From == "" || r.To == "" {
			return invalid("镜像改写规则的 from 和 to 都要填写")
		}
	}
	for ref, typ := range map[string]api.SecretType{e.Huggingface.TokenSecret: api.SecretToken, e.Modelscope.TokenSecret: api.SecretToken, e.CaSecret: api.SecretCA} {
		if err := checkSecret(ctx, q, ref, typ); err != nil {
			return err
		}
	}
	for _, ref := range e.RegistrySecrets {
		if err := checkSecret(ctx, q, ref, api.SecretRegistry); err != nil {
			return err
		}
	}
	return nil
}

func checkSecret(ctx context.Context, q store.Querier, name string, typ api.SecretType) error {
	if name == "" {
		return nil
	}
	sec, err := store.One[secret](ctx, q, `SELECT * FROM secrets WHERE name=$1`, name)
	if err == nil && !sees(ctx, sec.Project) {
		err = store.ErrNotFound
	}
	if err != nil {
		return orNotFound(err, "凭据", name)
	}
	if typ != "" && sec.Type != typ {
		return invalid("凭据 %s 的类型是 %s，这里需要 %s", name, sec.Type, typ)
	}
	return nil
}

// secretRefs 列出环境配置引用的凭据。
func secretRefs(e api.EnvSettings) []string {
	out := append([]string{e.Huggingface.TokenSecret, e.Modelscope.TokenSecret, e.CaSecret}, e.RegistrySecrets...)
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

// checkDomains 核对允许下载图片的域名，统一成小写并去重。
func checkDomains(in []string) ([]string, error) {
	var out []string
	for _, d := range in {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		if u, err := url.Parse("http://" + d); err != nil || u.Hostname() != d || strings.HasSuffix(d, ".") || strings.ContainsAny(d, "*%") {
			return nil, invalid("允许的域名 %q 不对：只写域名，例如 img.example.com，不要带 https://、端口、路径和通配符", d)
		}
		out = append(out, d)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// GetSettings 返回全局设置。
func (s *Server) GetSettings(w http.ResponseWriter, r *http.Request) {
	out := s.globalSettings()
	if out.GatewayAddress == "" {
		out.GatewayAddress = s.cfg.GatewayPublicURL
	}
	if plainUser(r.Context()) != nil { // 使用者只需要写调用代码用的地址，和成本的货币
		out = api.GlobalSettings{Version: out.Version, GatewayAddress: out.GatewayAddress, Currency: out.Currency}
	}
	writeJSON(w, http.StatusOK, out)
}

// checkZone 确认控制面和数据库都认得这个时区。和默认的一样就不存。
func (s *Server) checkZone(ctx context.Context, in *api.GlobalSettings) error {
	if in.TimeZone == wire.DefaultZone {
		in.TimeZone = ""
	}
	if in.TimeZone == "" {
		return nil
	}
	bad := invalid("不认得时区 %q。应写成 IANA 的名字，例如 Asia/Shanghai、UTC", in.TimeZone)
	if wire.Zone(in.TimeZone).String() != in.TimeZone {
		return bad
	}
	var ok bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name=$1)`, in.TimeZone).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return bad
	}
	return nil
}

// UpdateSettings 修改全局设置。
func (s *Server) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.GlobalSettings, error) {
		var in api.GlobalSettings
		if err := readJSON(w, r, &in); err != nil {
			return in, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "settings"
		if err := checkChannels(ctx, s.db, in.Channels); err != nil {
			return in, err
		}
		if err := checkSinks(ctx, s.db, in.LogSinks); err != nil {
			return in, err
		}
		if err := checkTracing(ctx, s.db, &in.Tracing); err != nil {
			return in, err
		}
		if err := checkIdentity(ctx, s.db, &in.Identity); err != nil {
			return in, err
		}
		if min(in.AuditRetentionDays, in.ShapeRetentionDays, in.MaxParallelDownloads, in.MigrateAfterSeconds) < 0 {
			return in, invalid("保留天数、并行下载数和等待时间不能是负数")
		}
		for _, v := range []float64{in.SlowFirstTokenSeconds, in.SlowRequestSeconds} {
			if v != 0 && (v < 0.1 || v > 3600) {
				return in, invalid("算慢的秒数要在 0.1 到 3600 之间；填 0 用默认值")
			}
		}
		if in.CapacitySafetyPercent != 0 && (in.CapacitySafetyPercent < 10 || in.CapacitySafetyPercent > 100) {
			return in, invalid("扩容的安全系数要在 10%% 到 100%% 之间")
		}
		domains, err := checkDomains(in.MediaDomains)
		if err != nil {
			return in, err
		}
		in.MediaDomains = domains
		if in.CatalogPublicKey != "" {
			if b, err := base64.StdEncoding.DecodeString(in.CatalogPublicKey); err != nil || len(b) != 32 {
				return in, invalid("catalogPublicKey 应为 base64 编码的 Ed25519 公钥（32 字节）")
			}
		}
		if in.CatalogUrl != "" && in.CatalogPublicKey == "" {
			return in, invalid("设置远程目录时必须同时设置签名公钥")
		}
		if in.RecipesUrl = strings.TrimRight(in.RecipesUrl, "/"); in.RecipesUrl != "" && !httpURL(in.RecipesUrl) {
			return in, invalid("官方配方的镜像地址应以 http:// 或 https:// 开头")
		}
		if err := checkEnv(ctx, s.db, in.Env); err != nil {
			return in, err
		}
		if err := s.checkZone(ctx, &in); err != nil {
			return in, err
		}
		if err := checkCurrency(&in.Currency); err != nil {
			return in, err
		}
		if err := s.checkBackup(ctx, &in.Backup); err != nil {
			return in, err
		}
		if in.GatewayAddress == s.cfg.GatewayPublicURL {
			in.GatewayAddress = "" // 和默认值相同就不存，以后改安装配置才会跟着变
		}
		s.accounts.Lock() // 换时区要重新算已用量，等手上的用量都写完
		defer s.accounts.Unlock()
		s.settingsMu.Lock()
		defer s.settingsMu.Unlock()
		old := s.settings
		if in.Version != old.Version {
			return in, staleVersion("设置", "")
		}
		in.Version++
		moved := wire.Zone(in.TimeZone).String() != wire.Zone(old.TimeZone).String()
		if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE cluster SET settings=$1 WHERE (settings->>'version')::bigint=$2`, store.JSON(in), old.Version)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return staleVersion("设置", "")
			}
			if moved {
				return rebuildLedger(ctx, tx, wire.Zone(in.TimeZone).String())
			}
			return nil
		}); err != nil {
			return in, err
		}
		s.settings = in
		old.Version = in.Version
		auditOf(ctx).detail = changeSummary(diffFields(old, in))
		return in, nil
	}()
	if err == nil {
		s.emit(r.Context(), api.LevelInfo, "settings", "SettingsUpdated", "修改了全局设置")
		s.wake()
	}
	reply(w, r, http.StatusOK, out, err)
}

// GetEffectiveConfig 返回节点当前生效的配置和每一项的来源。
func (s *Server) GetEffectiveConfig(w http.ResponseWriter, r *http.Request, name string, p api.GetEffectiveConfigParams) {
	out, err := func() ([]api.EffectiveSetting, error) {
		n, err := s.node(r.Context(), s.db, name)
		if err != nil {
			return nil, err
		}
		var spec *api.DeploymentSpec
		if p.Deployment != "" {
			d, rev, err := currentRevision(r.Context(), s.db, p.Deployment)
			if err == nil && !sees(r.Context(), d.Project) {
				err = notFound("部署", p.Deployment)
			}
			if err != nil {
				return nil, err
			}
			spec = &rev.Spec
		}
		_, eff := s.effective(n, spec)
		return nonNil(eff), nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

// ---------- 凭据 ----------

type secret struct {
	Name      string         `db:"name"`
	Type      api.SecretType `db:"type"`
	Version   int64          `db:"version"`
	Registry  string         `db:"registry"`
	Username  string         `db:"username"`
	Value     []byte         `db:"value"`
	CreatedAt time.Time      `db:"created_at"`
	UpdatedAt time.Time      `db:"updated_at"`
	Project   string         `db:"project"`
}

func (x *secret) view() api.Secret {
	return api.Secret{Name: x.Name, Project: x.Project, Type: x.Type, Version: x.Version, Registry: x.Registry, Username: x.Username, CreatedAt: x.CreatedAt, UpdatedAt: x.UpdatedAt}
}

// ListSecrets 列出凭据，只有名字没有值。
func (s *Server) ListSecrets(w http.ResponseWriter, r *http.Request) {
	xs, err := store.Many[secret](r.Context(), s.db, `SELECT * FROM secrets WHERE $1::text[] IS NULL OR project=ANY($1) ORDER BY name`, scopeOf(r.Context()))
	out := make([]api.Secret, len(xs))
	for i := range xs {
		out[i] = xs[i].view()
	}
	reply(w, r, http.StatusOK, out, err)
}

// PutSecret 创建或轮换凭据。轮换后新启动的副本使用新值。
func (s *Server) PutSecret(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.Secret, error) {
		var in api.SecretInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Secret{}, err
		}
		auditOf(r.Context()).object = "secret/" + name
		if !objectRe.MatchString(name) {
			return api.Secret{}, invalid("%s", objectRule)
		}
		if !in.Type.Valid() {
			return api.Secret{}, invalid("凭据类型应为 token、registry、ca 或 opaque")
		}
		if in.Value == "" {
			return api.Secret{}, invalid("凭据的值不能为空")
		}
		if in.Type == api.SecretRegistry && in.Registry == "" {
			return api.Secret{}, invalid("镜像仓库凭据要填写仓库地址，例如 harbor.corp")
		}
		old, err := store.One[secret](r.Context(), s.db, `SELECT * FROM secrets WHERE name=$1`, name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return api.Secret{}, err
		}
		project, err := resolveProject(r.Context(), s.db, in.Project, old.Project)
		if err != nil {
			return api.Secret{}, err
		}
		x, err := store.One[secret](r.Context(), s.db, `INSERT INTO secrets (name, type, registry, username, value, project) VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (name) DO UPDATE SET type=excluded.type, registry=excluded.registry, username=excluded.username, value=excluded.value, version=secrets.version+1, updated_at=now() RETURNING *`,
			name, in.Type, in.Registry, in.Username, s.box.Seal("secret/"+name, in.Value), project)
		return x.view(), err
	}()
	if err == nil {
		what := "创建了凭据"
		if out.Version > 1 {
			what = "轮换了凭据，之后启动的副本使用新值；外部来源马上使用新值"
		}
		s.emit(r.Context(), api.LevelInfo, "secret/"+name, "SecretUpdated", what)
		s.wake()
	}
	reply(w, r, http.StatusOK, out, err)
}

// DeleteSecret 删除凭据。仍被引用时拒绝。
func (s *Server) DeleteSecret(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	auditOf(ctx).object = "secret/" + name
	err := s.locked(ctx, func(tx pgx.Tx) error {
		used, err := s.secretUsers(ctx, tx, name)
		if err != nil {
			return err
		}
		if len(used) > 0 {
			return conflict("凭据 %s 正被 %s 使用，请先去掉引用", name, strings.Join(used, "、"))
		}
		tag, err := tx.Exec(ctx, `DELETE FROM secrets WHERE name=$1`, name)
		if err == nil && tag.RowsAffected() == 0 {
			return notFound("凭据", name)
		}
		return err
	})
	if err == nil {
		s.emit(ctx, api.LevelInfo, "secret/"+name, "SecretDeleted", "删除了凭据")
	}
	noContent(w, r, err)
}

func (s *Server) secretUsers(ctx context.Context, tx pgx.Tx, name string) ([]string, error) {
	var out []string
	g := s.globalSettings()
	if slices.Contains(settingSecrets(&g), name) {
		out = append(out, "全局设置")
	}
	w, err := s.loadWorld(ctx, tx)
	if err != nil {
		return nil, err
	}
	ps, err := store.Many[pool](ctx, tx, `SELECT * FROM pools ORDER BY name`)
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		if slices.Contains(secretRefs(p.Settings), name) {
			out = append(out, "资源池 "+p.Name)
		}
	}
	for _, n := range catalog.SortedKeys(w.Nodes) {
		if slices.Contains(secretRefs(w.Nodes[n].Settings), name) {
			out = append(out, "节点 "+n)
		}
	}
	es, err := getExternals(ctx, tx)
	if err != nil {
		return nil, err
	}
	for _, k := range slices.Sorted(maps.Keys(es)) {
		if es[k].Spec.Secret == name {
			out = append(out, "外部来源 "+k)
		}
	}
	for _, d := range w.Deployments {
		for _, rev := range d.Revisions {
			if slices.Contains(specSecrets(&rev.Spec), name) {
				out = append(out, "部署 "+d.Name)
				break
			}
		}
	}
	return out, nil
}

func specSecrets(sp *api.DeploymentSpec) []string {
	out := secretRefs(sp.Settings)
	if sp.Model.TokenSecret != "" {
		out = append(out, sp.Model.TokenSecret)
	}
	for _, n := range sp.EnvSecrets {
		out = append(out, n)
	}
	return out
}

// openSecret 取出凭据的明文，只在最终使用处调用。
func (s *Server) openSecret(ctx context.Context, q store.Querier, name string) (*secret, string, error) {
	x, err := store.One[secret](ctx, q, `SELECT * FROM secrets WHERE name=$1`, name)
	if err != nil {
		return nil, "", orNotFound(err, "凭据", name)
	}
	v, err := s.box.Open("secret/"+name, x.Value)
	if err != nil {
		return nil, "", fmt.Errorf("凭据 %s：%w", name, err)
	}
	return &x, v, nil
}
