// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// projectFlags 是新建和修改项目共用的选项。只提交写了的那些。
type projectFlags struct {
	fs                       *flag.FlagSet
	desc, pools, members     string
	quota, sessions, waiting int
	rpm, tpm, ipm            int64
	usage, person            quotaFlag
}

func (x *projectFlags) register(f *flag.FlagSet) {
	x.fs = f
	f.StringVar(&x.desc, "description", "", "说明")
	f.IntVar(&x.quota, "quota", 0, "卡数配额，0 表示不限")
	f.StringVar(&x.pools, "pools", "", "能用哪些资源池，逗号分隔；空表示全部")
	f.StringVar(&x.members, "members", "", "成员，逗号分隔")
	f.Int64Var(&x.rpm, "rpm", 0, "每分钟请求数，0 表示不限")
	f.Int64Var(&x.tpm, "tpm", 0, "每分钟 token 数，0 表示不限")
	f.Int64Var(&x.ipm, "ipm", 0, "每分钟图片张数，0 表示不限")
	f.IntVar(&x.sessions, "max-sessions", 0, "实时会话数，0 表示不限")
	f.IntVar(&x.waiting, "max-inflight", 0, "在途请求数，0 表示不限")
	f.Var(&x.usage, "usage-quota", "整个项目的"+quotaUsage)
	f.Var(&x.person, "person-quota", "每个人默认的"+quotaUsage)
}

// submit 新建或修改项目。每个人的默认额度由项目管理员定，是另一个接口。
func (x *projectFlags) submit(ctx context.Context, s *session, method, path string, p api.Project) error {
	in := x.body(p)
	person := false
	x.fs.Visit(func(f *flag.Flag) { person = person || f.Name == "person-quota" })
	if !person || x.fs.NFlag() > 1 || method == "POST" {
		if err := s.call(ctx, method, path, in, nil); err != nil {
			return err
		}
	}
	if !person {
		return nil
	}
	return s.call(ctx, "PUT", "/projects/"+esc(p.Name)+"/person-quota", x.person.Quota, nil)
}

// body 在已有的项目上改掉写了的选项。用 map 提交，才能把名单清空。
func (x *projectFlags) body(p api.Project) map[string]any {
	in := map[string]any{"name": p.Name, "version": p.Version, "description": p.Description, "deviceQuota": p.DeviceQuota, "pools": append([]string{}, p.Pools...)}
	x.fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "description":
			in["description"] = x.desc
		case "quota":
			in["deviceQuota"] = x.quota
		case "pools":
			in["pools"] = append([]string{}, list(x.pools)...)
		case "members":
			in["members"] = append([]string{}, list(x.members)...)
		case "rpm":
			p.Limits.Rpm = x.rpm
		case "tpm":
			p.Limits.Tpm = x.tpm
		case "ipm":
			p.Limits.Ipm = x.ipm
		case "max-sessions":
			p.Limits.MaxSessions = x.sessions
		case "max-inflight":
			p.Limits.MaxInflight = x.waiting
		case "usage-quota":
			p.Quota = x.usage.Quota
		}
	})
	in["limits"], in["quota"] = p.Limits, p.Quota
	return in
}

func quota(used, limit int) string {
	if limit == 0 {
		return fmt.Sprintf("%d / 不限", used)
	}
	return fmt.Sprintf("%d / %d", used, limit)
}

func init() {
	register(command{"project ls", "", "列出项目", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var ps []api.Project
		if err := s.call(ctx, "GET", "/projects", nil, &ps); err != nil {
			return err
		}
		table("名称\t已用卡 / 配额\t已用额度\t资源池\t部署\t服务\t密钥\t成员\t说明", func(add func(...any)) {
			for _, p := range ps {
				pools := strings.Join(p.Pools, ",")
				if pools == "" {
					pools = "全部"
				}
				add(p.Name, quota(p.DevicesUsed, p.DeviceQuota), quotaCell(p.Quota, p.QuotaUsed), pools, p.Deployments, p.Services, p.ApiKeys, len(p.Members), p.Description)
			}
		})
		return nil
	})})
	var made, changed projectFlags
	register(command{"project create", "名称 [--quota 卡数] [--usage-quota 额度] [--pools 池,池] [--members 用户,用户]", "新建项目", remote(1, 1, made.register, func(ctx context.Context, s *session, p []string) error {
		return made.submit(ctx, s, "POST", "/projects", api.Project{Name: p[0]})
	})})
	register(command{"project set", "名称 [--quota 卡数] [--usage-quota 额度] [--pools 池,池] [--members 用户,用户]", "修改项目；没写的选项保持不变", remote(1, 1, changed.register, func(ctx context.Context, s *session, p []string) error {
		var old api.Project
		if err := s.call(ctx, "GET", "/projects/"+esc(p[0]), nil, &old); err != nil {
			return err
		}
		return changed.submit(ctx, s, "PUT", "/projects/"+esc(p[0]), old)
	})})
	register(command{"project rm", "名称", "删除空项目", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/projects/"+esc(p[0]), nil, nil)
	})})
	var deps, svcs, keys, secrets string
	register(command{"project move", "项目 [--deployments 名,名] [--services 名,名] [--keys 编号] [--secrets 名,名]", "把对象移到这个项目；有引用关系的要一起移", remote(1, 1, func(f *flag.FlagSet) {
		f.StringVar(&deps, "deployments", "", "部署，逗号分隔")
		f.StringVar(&svcs, "services", "", "服务，逗号分隔")
		f.StringVar(&keys, "keys", "", "API 密钥编号，逗号分隔")
		f.StringVar(&secrets, "secrets", "", "凭据，逗号分隔")
	}, func(ctx context.Context, s *session, p []string) error {
		in := api.ProjectMove{Deployments: list(deps), Services: list(svcs), ApiKeys: list(keys), Secrets: list(secrets)}
		if len(in.Deployments)+len(in.Services)+len(in.ApiKeys)+len(in.Secrets) == 0 {
			return errUsage
		}
		return s.call(ctx, "POST", "/projects/"+esc(p[0])+"/move", in, nil)
	})})

	register(command{"pool ls", "", "列出资源池", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var ps []api.Pool
		if err := s.call(ctx, "GET", "/pools", nil, &ps); err != nil {
			return err
		}
		table("名称\t节点\t已用卡 / 总数\t网关\t网关地址\t说明", func(add func(...any)) {
			for _, p := range ps {
				add(p.Name, len(p.Nodes), fmt.Sprintf("%d / %d", p.DevicesUsed, p.Devices), len(p.Gateways), p.GatewayAddress, p.Description)
			}
		})
		return nil
	})})
	var desc, address string
	poolFlags := func(f *flag.FlagSet) {
		f.StringVar(&desc, "description", "", "说明")
		f.StringVar(&address, "gateway-address", "", "这个资源池自己的网关地址，给调用方看")
	}
	register(command{"pool create", "名称 [--gateway-address 地址]", "新建资源池", remote(1, 1, poolFlags, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "POST", "/pools", api.PoolInput{Name: p[0], Description: desc, GatewayAddress: address}, nil)
	})})
	register(command{"pool rm", "名称", "删除没有节点的资源池", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/pools/"+esc(p[0]), nil, nil)
	})})
	register(command{"node pool", "节点 资源池", "把节点移到资源池；正在运行的副本不受影响", remote(2, 2, nil, func(ctx context.Context, s *session, p []string) error {
		var n api.Node
		if err := s.call(ctx, "GET", "/nodes/"+esc(p[0]), nil, &n); err != nil {
			return err
		}
		return s.call(ctx, "PUT", "/nodes/"+esc(p[0]), api.NodeInput{Version: n.Version, Pool: p[1], Labels: n.Labels, DataAddress: n.DataAddress, Settings: n.Settings}, nil)
	})})
}

// ssoLogin 用浏览器登录：在本机随机端口等结果。代码要配上只有本进程知道的随机数才能换到令牌，被别人看到也没用。
func ssoLogin(ctx context.Context, s *session) (r api.LoginResult, err error) {
	var m api.LoginMethods
	if err := s.call(ctx, "GET", "/auth/methods", nil, &m); err != nil {
		return r, err
	}
	if m.Oidc == "" {
		return r, errors.New("控制面没有启用单点登录")
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return r, err
	}
	verifier, got := wire.NewSecret(""), make(chan url.Values, 1)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/" || q.Get("code")+q.Get("error") == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintln(w, "可以关掉这个页面，回到命令行了。")
		select {
		case got <- q:
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	q := url.Values{"port": {strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}, "challenge": {wire.HashKey(verifier)}}
	fmt.Fprintf(os.Stderr, "请在本机的浏览器里打开下面的地址登录（10 分钟内有效）：\n\n%s/api/v1/auth/oidc/login?%s\n\n", s.Server, q.Encode())
	select {
	case <-ctx.Done():
		return r, ctx.Err()
	case <-time.After(10 * time.Minute):
		return r, errors.New("等待登录超时")
	case q := <-got:
		if e := q.Get("error"); e != "" {
			return r, errors.New(e)
		}
		err := s.call(ctx, "POST", "/auth/oidc/exchange", api.OidcExchange{Code: q.Get("code"), Verifier: verifier}, &r)
		return r, err
	}
}
