// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
)

// remote 包装需要登录的命令。flags 在解析前登记选项。
func remote(least, most int, flags func(*flag.FlagSet), run func(context.Context, *session, []string) error) func(context.Context, *flag.FlagSet, []string) error {
	return func(ctx context.Context, fs *flag.FlagSet, args []string) error {
		if flags != nil {
			flags(fs)
		}
		pos, err := parse(fs, args, least, most)
		if err != nil {
			return err
		}
		s, err := loadSession()
		if err != nil {
			return err
		}
		return run(ctx, s, pos)
	}
}

func since(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	}
	return fmt.Sprintf("%d 天前", int(d.Hours()/24))
}

func gib(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }

// list 拆开逗号分隔的名字。
func list(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

func printUpgrade(u api.NodeUpgrade) {
	states := map[api.NodeUpgradeState]string{api.UpgradeCanary: "正在升级第一批", api.UpgradeWaiting: "第一批已升级，等待确认", api.UpgradeRolling: "正在升级其余节点", api.UpgradeAllDone: "已完成", api.UpgradeStopped: "有节点失败，已停下", api.UpgradeCancelled: "已取消"}
	fmt.Fprintf(os.Stderr, "升级 %s（%s）：%s\n", u.Id, u.Image, states[u.State])
	if u.State == api.UpgradeWaiting {
		fmt.Fprintf(os.Stderr, "确认没问题后运行：yaihub node upgrade-continue %s\n", u.Id)
	}
	node := map[api.UpgradeNodeState]string{api.UpgradePending: "等待", api.UpgradeRunning: "升级中", api.UpgradeDone: "已升级", api.UpgradeFailed: "失败", api.UpgradeSkipped: "未升级"}
	table("节点\t批次\t状态\t说明", func(add func(...any)) {
		for _, n := range u.Nodes {
			batch := "其余"
			if n.Canary {
				batch = "第一批"
			}
			add(n.Node, batch, node[n.State], n.Message)
		}
	})
}

func init() {
	var ttl int
	register(command{"node add", "[--ttl 60]", "打印一次性的节点加入命令", remote(0, 0, func(f *flag.FlagSet) { f.IntVar(&ttl, "ttl", 60, "令牌有效多少分钟") }, func(ctx context.Context, s *session, _ []string) error {
		var t api.NodeToken
		if err := s.call(ctx, "POST", "/node-tokens", api.NodeTokenInput{TtlMinutes: ttl}, &t); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "在要加入的节点上运行（%s 前有效，只能用一次）：\n\n", t.ExpiresAt.Local().Format("15:04"))
		fmt.Println(t.Command)
		return nil
	})})
	register(command{"node ls", "", "列出节点", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var ns []api.Node
		if err := s.call(ctx, "GET", "/nodes", nil, &ns); err != nil {
			return err
		}
		table("名称\t资源池\t状态\t加速卡\t已用\t驱动\t节点代理\t心跳", func(add func(...any)) {
			for _, n := range ns {
				used := 0
				model := ""
				for _, d := range n.Devices {
					model = d.Model
					if d.Replica != "" {
						used++
					}
				}
				st := map[api.NodeState]string{api.NodeOnline: "在线", api.NodeLost: "失联", api.NodeMaintenance: "维护中"}[n.State]
				if n.Draining {
					st += "，排空中"
				} else if n.Cordoned {
					st += "，已封锁"
				}
				if n.Busy != "" {
					st += "，" + n.Busy
				}
				add(n.Name, n.Pool, st, fmt.Sprintf("%d × %s", len(n.Devices), model), used, n.Inventory.DriverVersion, n.AgentVersion, since(n.LastSeen))
			}
		})
		return nil
	})})
	for _, a := range [][2]string{{"cordon", "封锁：不再放新副本"}, {"uncordon", "解除封锁"}, {"drain", "排空：先在别处启动副本，再停掉这里的"}, {"maintenance", "进入维护"}, {"resume", "结束维护"}} {
		register(command{"node " + a[0], "名称", a[1], remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
			return s.call(ctx, "POST", "/nodes/"+esc(p[0])+"/actions", api.NodeAction{Action: api.NodeActionAction(a[0])}, nil)
		})})
	}
	var image string
	register(command{"node upgrade", "名称 --image 镜像", "升级节点代理，不影响副本", remote(1, 1, func(f *flag.FlagSet) { f.StringVar(&image, "image", "", "新的节点代理镜像") }, func(ctx context.Context, s *session, p []string) error {
		return job(ctx, s, p[0], api.NodeAction{Action: "upgrade", Image: image}, nil)
	})})
	register(command{"node check", "名称", "检查数据面连通性", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return job(ctx, s, p[0], api.NodeAction{Action: "connectivity"}, func(n *api.Node) []api.CheckResult { return n.Connectivity })
	})})
	register(command{"node accept", "名称", "运行节点验收", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return job(ctx, s, p[0], api.NodeAction{Action: "acceptance"}, func(n *api.Node) []api.CheckResult { return n.Acceptance })
	})})
	register(command{"node clean-orphans", "名称", "清理恢复备份之前留下的旧容器", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return job(ctx, s, p[0], api.NodeAction{Action: "clean_orphans"}, nil)
	})})
	register(command{"node comm-test", "名称 名称 [名称…]", "测试几台节点之间的通信带宽，节点要先排空", remote(2, 64, nil, func(ctx context.Context, s *session, p []string) error {
		return job(ctx, s, p[0], api.NodeAction{Action: "comm_test", Nodes: p[1:]}, func(n *api.Node) (out []api.CheckResult) {
			for _, c := range n.Acceptance {
				if c.Name == launch.CommTestName {
					out = append(out, c)
				}
			}
			return out
		})
	})})
	var upNodes, upCanary string
	register(command{"node upgrade-all", "镜像 [--nodes 名称,…] [--canary 名称,…]", "分批升级节点代理：先升级一批，确认后再升级其余", remote(1, 1, func(f *flag.FlagSet) {
		f.StringVar(&upNodes, "nodes", "", "要升级的节点，逗号分隔；默认全部")
		f.StringVar(&upCanary, "canary", "", "先升级的节点，逗号分隔；默认第一台")
	}, func(ctx context.Context, s *session, p []string) error {
		var u api.NodeUpgrade
		if err := s.call(ctx, "POST", "/node-upgrades", api.NodeUpgradeInput{Image: p[0], Nodes: list(upNodes), Canary: list(upCanary)}, &u); err != nil {
			return err
		}
		printUpgrade(u)
		return nil
	})})
	register(command{"node upgrades", "", "查看分批升级的进度", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var us []api.NodeUpgrade
		if err := s.call(ctx, "GET", "/node-upgrades", nil, &us); err != nil {
			return err
		}
		if len(us) == 0 {
			return errors.New("还没有分批升级过")
		}
		printUpgrade(us[0])
		return nil
	})})
	for _, a := range []struct{ cmd, action, help string }{{"node upgrade-continue", "continue", "确认第一批没问题，继续升级其余节点"}, {"node upgrade-cancel", "cancel", "取消分批升级；已升级的不回退"}} {
		register(command{a.cmd, "编号", a.help, remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
			var u api.NodeUpgrade
			if err := s.call(ctx, "POST", "/node-upgrades/"+esc(p[0])+"/actions", api.NodeUpgradeAction{Action: api.NodeUpgradeActionAction(a.action)}, &u); err != nil {
				return err
			}
			printUpgrade(u)
			return nil
		})})
	}
	var clean bool
	register(command{"node rm", "名称 [--clean-cache]", "移除节点（必须先排空）", remote(1, 1, func(f *flag.FlagSet) { f.BoolVar(&clean, "clean-cache", false, "同时清理模型缓存") }, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/nodes/"+esc(p[0])+"?cleanCache="+strconv.FormatBool(clean), nil, nil)
	})})

	register(command{"model ls", "", "列出模型版本和缓存", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var ms []api.ModelVersion
		if err := s.call(ctx, "GET", "/models", nil, &ms); err != nil {
			return err
		}
		table("编号\t来源\t模型\t修订\t大小\t已缓存节点\t使用者", func(add func(...any)) {
			for _, m := range ms {
				var on []string
				for _, c := range m.Caches {
					switch {
					case c.State == api.CacheComplete:
						on = append(on, c.Node)
					case c.State == api.CacheDownloading && c.SizeBytes > 0:
						on = append(on, fmt.Sprintf("%s(下载中 %d%%)", c.Node, c.DoneBytes*100/c.SizeBytes))
					default:
						on = append(on, fmt.Sprintf("%s(%s)", c.Node, c.State))
					}
				}
				add(m.Id, m.Source, m.Name, m.Revision[:min(len(m.Revision), 12)], gib(m.SizeBytes), strings.Join(on, ","), strings.Join(m.UsedBy, ","))
			}
		})
		return nil
	})})
	var name, node, source, rev, nodes, shared string
	var pin bool
	register(command{"model import", "目录 --name 模型名 [--revision 版本号] [--node 节点] [--shared-dir 共享目录]", "从节点的本地目录离线导入模型", remote(1, 1, func(f *flag.FlagSet) {
		f.StringVar(&name, "name", "", "模型名，例如 deepseek-ai/DeepSeek-R1")
		f.StringVar(&node, "node", "", "目录在哪台节点上，默认本机主机名")
		f.StringVar(&rev, "revision", "", "提交哈希或自定义版本号，部署时用它引用；默认按导入时间生成")
		f.StringVar(&shared, "shared-dir", "", "写进节点设置里的这个共享目录，供其他节点直接读取；默认写进节点自己的缓存")
	}, func(ctx context.Context, s *session, p []string) error {
		if name == "" {
			return errUsage
		}
		if node == "" {
			node, _ = os.Hostname()
		}
		dir, err := filepath.Abs(p[0])
		if err != nil {
			return err
		}
		var m api.ModelVersion
		if err := s.call(ctx, "POST", "/models", api.ModelAdd{Model: api.ModelRef{Source: api.SourceImported, Id: name, Revision: rev}, Nodes: []string{node}, ImportPath: dir, SharedDir: shared}, &m); err != nil {
			return err
		}
		fmt.Printf("正在 %s 上导入，编号 %s。用 yaihub model ls 查看进度。\n", node, m.Id)
		return nil
	})})
	register(command{"model add", "模型名 --nodes 节点,节点", "提前下载模型到节点", remote(1, 1, func(f *flag.FlagSet) {
		f.StringVar(&source, "source", "huggingface", "huggingface 或 modelscope")
		f.StringVar(&rev, "revision", "", "分支、标签或提交，默认主分支")
		f.StringVar(&nodes, "nodes", "", "逗号分隔的节点名")
		f.BoolVar(&pin, "pin", false, "固定，不自动清理")
	}, func(ctx context.Context, s *session, p []string) error {
		if nodes == "" {
			return errUsage
		}
		var m api.ModelVersion
		if err := s.call(ctx, "POST", "/models", api.ModelAdd{Model: api.ModelRef{Source: api.ModelSource(source), Id: p[0], Revision: rev}, Nodes: strings.Split(nodes, ","), Pin: pin}, &m); err != nil {
			return err
		}
		fmt.Printf("已开始下载 %s@%s，编号 %s\n", m.Name, m.Revision, m.Id)
		return nil
	})})
	register(command{"model rm", "编号", "删除模型在所有节点上的缓存", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/models/"+esc(p[0]), nil, nil)
	})})

	register(command{"deploy ls", "", "列出部署", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var ds []api.Deployment
		if err := s.call(ctx, "GET", "/deployments", nil, &ds); err != nil {
			return err
		}
		table("名称\t项目\t状态\t就绪\t修订\t引擎\t模型\t说明", func(add func(...any)) {
			for _, d := range ds {
				ready := fmt.Sprintf("%d/%d", d.Ready, d.Replicas)
				if a := d.Autoscale; a != nil {
					ready += fmt.Sprintf("（自动 %d–%d）", a.Min, a.Max)
				}
				add(d.Name, d.Project, d.State, ready, d.Revision, d.Spec.Engine+" "+d.Spec.EngineVersion, d.Spec.Model.Id, d.Message)
			}
		})
		return nil
	})})
	register(command{"deploy get", "名称", "查看部署的副本", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		var rs []api.Replica
		if err := s.call(ctx, "GET", "/deployments/"+esc(p[0])+"/replicas", nil, &rs); err != nil {
			return err
		}
		table("编号\t序号\t修订\t状态\t节点\t加速卡\t阶段\t说明", func(add func(...any)) {
			for _, r := range rs {
				msg := r.Reason
				if r.Diagnosis.Title != "" {
					msg = r.Diagnosis.Title + "。" + r.Diagnosis.Advice
					if r.State != api.ReplicaFailed {
						msg = "正在重试。上一次：" + msg
					}
				}
				for _, m := range r.Members {
					add(r.Id, r.Index, r.Revision, r.State, m.Node, strings.Trim(fmt.Sprint(m.DeviceIndexes), "[]"), m.Phase, msg)
				}
				if len(r.Members) == 0 {
					add(r.Id, r.Index, r.Revision, r.State, "", "", "", msg)
				}
			}
		})
		return nil
	})})
	for _, x := range [][3]string{
		{"stop", "停止部署：处理完手上的请求就停，腾出加速卡。设置、修订和模型缓存都保留", "正在停止。要恢复：yaihub deploy start %s\n"},
		{"start", "启动停掉的部署，恢复原来的副本数或自动扩缩", "正在启动，用 yaihub deploy ls 看进度\n"},
	} {
		register(command{"deploy " + x[0], "名称", x[1], remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
			if err := s.call(ctx, "POST", "/deployments/"+esc(p[0])+"/actions", api.DeploymentAction{Action: api.DeploymentActionAction(x[0])}, nil); err != nil {
				return err
			}
			fmt.Print(strings.ReplaceAll(x[2], "%s", p[0]))
			return nil
		})})
	}
	register(command{"deploy scale", "名称 副本数", "调整副本数", remote(2, 2, nil, func(ctx context.Context, s *session, p []string) error {
		n, err := strconv.Atoi(p[1])
		if err != nil {
			return errUsage
		}
		return s.call(ctx, "POST", "/deployments/"+esc(p[0])+"/actions", api.DeploymentAction{Action: "scale", Replicas: n}, nil)
	})})
	var to int
	var down bool
	register(command{"deploy limit", "名称 [个数]", "看或改每个副本同时处理几个请求，超过的在网关排队；0 表示不限。不重启副本", remote(1, 2, nil, runLimit)})
	var auto autoscaleFlags
	register(command{"deploy autoscale", "名称 [--min 个数] [--max 个数] [--per-replica 个数] [--target 比例] [--schedule 时间=个数] [--off]", "看或改自动扩缩：按正在处理和排队的请求数，在上下限之间增减副本", remote(1, 1, auto.add, auto.run)})
	register(command{"deploy rollback", "名称 --to 修订", "切回旧修订", remote(1, 1, func(f *flag.FlagSet) {
		f.IntVar(&to, "to", 0, "修订号")
		f.BoolVar(&down, "allow-downtime", false, "只有 1 个副本且资源不够时，允许先停后起")
	}, func(ctx context.Context, s *session, p []string) error {
		if to == 0 {
			return errUsage
		}
		return s.call(ctx, "POST", "/deployments/"+esc(p[0])+"/actions", api.DeploymentAction{Action: "rollback", Revision: to, AllowDowntime: down}, nil)
	})})
	register(command{"deploy retry", "名称", "重新启动失败的副本", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "POST", "/deployments/"+esc(p[0])+"/actions", api.DeploymentAction{Action: "retry"}, nil)
	})})
	register(command{"deploy restart", "名称 副本编号", "重启一个副本", remote(2, 2, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "POST", "/deployments/"+esc(p[0])+"/replicas/"+esc(p[1])+"/restart", nil, nil)
	})})
	register(command{"deploy rm", "名称", "删除部署", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/deployments/"+esc(p[0]), nil, nil)
	})})
	var follow bool
	var tail int
	var replica string
	register(command{"deploy logs", "名称 [-f]", "查看全部副本的日志", remote(1, 1, func(f *flag.FlagSet) {
		f.BoolVar(&follow, "f", false, "持续跟随")
		f.IntVar(&tail, "tail", 200, "先显示最后多少行")
		f.StringVar(&replica, "replica", "", "只看一个副本")
	}, func(ctx context.Context, s *session, p []string) error {
		return logs(ctx, s, p[0], replica, tail, follow)
	})})

	register(command{"service ls", "", "列出服务", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var vs []api.Service
		if err := s.call(ctx, "GET", "/services", nil, &vs); err != nil {
			return err
		}
		table("名称\t项目\t状态\t就绪副本\t分流\t每分钟请求\t首字延迟 P95", func(add func(...any)) {
			for _, v := range vs {
				var ts []string
				for _, t := range v.Spec.Targets {
					ts = append(ts, fmt.Sprintf("%s=%d", targetText(t), t.Weight))
				}
				split := strings.Join(ts, " ")
				if len(v.Spec.Fallback) > 0 {
					split += "，备用 " + fallbackText(v.Spec.Fallback)
				}
				state := string(v.State)
				if u := v.UsingFallback; u != nil {
					state += "，正在用备用目标 " + u.Target
				}
				if v.OverloadedSince != nil {
					state += "，忙不过来，在拒绝请求"
				}
				add(v.Name, v.Project, state, v.ReadyReplicas, split, fmt.Sprintf("%.1f", v.RequestsPerMinute), fmt.Sprintf("%.0f ms", v.TtftP95))
			}
		})
		return nil
	})})
	var busy, spareBusy overloadFlag
	register(command{"service split", "名称 目标=权重 [目标=权重…] [--on-overload]", "调整分流。目标写" + targetUsage, remote(2, -1, busy.register, func(ctx context.Context, s *session, p []string) error {
		var v api.Service
		if err := s.call(ctx, "GET", "/services/"+esc(p[0]), nil, &v); err != nil {
			return err
		}
		old := v.Spec.Targets
		v.Spec.Targets = nil
		for _, x := range p[1:] {
			i := strings.LastIndex(x, "=")
			n, err := strconv.Atoi(x[i+1:])
			if i < 0 || err != nil {
				return errUsage
			}
			t := parseTarget(x[:i])
			t.Weight = n
			busy.apply(&t, old)
			v.Spec.Targets = append(v.Spec.Targets, t)
		}
		return s.call(ctx, "PUT", "/services/"+esc(p[0]), api.ServiceInput{Name: p[0], Version: v.Version, Spec: v.Spec}, nil)
	})})
	var alone bool
	register(command{"service fallback", "名称 [目标…] [--on-overload]", "看或改备用目标：分流的目标都用不了时，按写的顺序试。目标写" + targetUsage, remote(1, -1, func(f *flag.FlagSet) {
		spareBusy.register(f)
		f.BoolVar(&alone, "none", false, "去掉备用目标")
	}, func(ctx context.Context, s *session, p []string) error {
		if alone && len(p) > 1 {
			return errUsage
		}
		var v api.Service
		if err := s.call(ctx, "GET", "/services/"+esc(p[0]), nil, &v); err != nil {
			return err
		}
		if alone || len(p) > 1 {
			old := spareTargets(v.Spec.Fallback)
			v.Spec.Fallback = nil
			for _, x := range p[1:] {
				t := parseTarget(x)
				spareBusy.apply(&t, old)
				v.Spec.Fallback = append(v.Spec.Fallback, api.ServiceFallback{Deployment: t.Deployment, Adapter: t.Adapter, External: t.External, Model: t.Model, OnOverload: t.OnOverload})
			}
			if err := s.call(ctx, "PUT", "/services/"+esc(p[0]), api.ServiceInput{Name: p[0], Version: v.Version, Spec: v.Spec}, &v); err != nil {
				return err
			}
		}
		if len(v.Spec.Fallback) == 0 {
			fmt.Println("没有备用目标")
			return nil
		}
		fmt.Println("备用目标，按顺序试：" + fallbackText(v.Spec.Fallback))
		if u := v.UsingFallback; u != nil {
			why := "分流的目标都用不了"
			if u.Busy {
				why = "分流的部署忙不过来"
			}
			fmt.Printf("%s，正在用 %s，从 %s 开始\n", why, u.Target, u.Since.Local().Format(time.DateTime))
		}
		return nil
	})})

	var most int
	var longest string
	var reset bool
	register(command{"service queue", "名称 [--max 50] [--timeout 10s]", "看或改排队：最多几个请求在排队，最多排多久。部署设了 deploy limit 才会排队", remote(1, 1, func(f *flag.FlagSet) {
		f.IntVar(&most, "max", -1, "最多几个在排队，0 表示不排队；默认和部署能同时处理的总数一样多")
		f.StringVar(&longest, "timeout", "", "最多排多久，默认 10s")
		f.BoolVar(&reset, "default", false, "都改回默认")
	}, func(ctx context.Context, s *session, p []string) error {
		if reset && (most >= 0 || longest != "") {
			return errUsage
		}
		var v api.Service
		if err := s.call(ctx, "GET", "/services/"+esc(p[0]), nil, &v); err != nil {
			return err
		}
		if reset || most >= 0 || longest != "" {
			if reset {
				v.Spec.MaxQueue, v.Spec.QueueTimeout = nil, ""
			}
			if most >= 0 {
				v.Spec.MaxQueue = &most
			}
			if longest != "" {
				v.Spec.QueueTimeout = longest
			}
			if err := s.call(ctx, "PUT", "/services/"+esc(p[0]), api.ServiceInput{Name: p[0], Version: v.Version, Spec: v.Spec}, &v); err != nil {
				return err
			}
		}
		fmt.Println(queueText(&v.Spec))
		if v.OverloadedSince != nil {
			fmt.Printf("忙不过来，从 %s 开始拒绝请求\n", v.OverloadedSince.Local().Format(time.DateTime))
		}
		return nil
	})})

	register(command{"service routing", "名称 [least_inflight | least_load | prefix]", "看或改选副本的方式：least_inflight 正在处理的请求最少（默认），least_load 排队数和待处理 token 数最少，prefix 开头相同的请求去同一个副本", remote(1, 2, nil, func(ctx context.Context, s *session, p []string) error {
		var v api.Service
		if err := s.call(ctx, "GET", "/services/"+esc(p[0]), nil, &v); err != nil {
			return err
		}
		if len(p) == 2 {
			v.Spec.Routing = p[1]
			if err := s.call(ctx, "PUT", "/services/"+esc(p[0]), api.ServiceInput{Name: p[0], Version: v.Version, Spec: v.Spec}, &v); err != nil {
				return err
			}
		}
		fmt.Println("选副本：" + v.Balancing)
		if v.CacheHitRate != nil {
			fmt.Printf("最近 1 小时的输入 token 里，%.0f%% 命中了缓存\n", *v.CacheHitRate*100)
		} else {
			fmt.Println("最近 1 小时没有命中缓存的记录：可能没有请求，也可能引擎没有报告")
		}
		return nil
	})})

	var price api.ServicePrice
	var none bool
	register(command{"service price", "名称 [--input 元 --output 元]", "看或改服务的单价，用来算内部成本；只影响以后的请求", remote(1, 1, func(f *flag.FlagSet) {
		price = api.ServicePrice{}
		f.Float64Var(&price.Input, "input", 0, "每百万输入 token 多少钱")
		f.Func("cached-input", "每百万命中缓存的输入 token 多少钱；默认和 --input 一样", func(s string) error {
			v, err := strconv.ParseFloat(s, 64)
			price.CachedInput = &v
			return err
		})
		f.Float64Var(&price.Output, "output", 0, "每百万输出 token 多少钱")
		f.Float64Var(&price.Image, "image", 0, "每张图片多少钱")
		f.BoolVar(&none, "none", false, "去掉单价，不再算成本")
	}, func(ctx context.Context, s *session, p []string) error {
		var v api.Service
		if err := s.call(ctx, "GET", "/services/"+esc(p[0]), nil, &v); err != nil {
			return err
		}
		if set := price != (api.ServicePrice{}); set || none {
			if v.Spec.Price = nil; !none {
				v.Spec.Price = &price
			}
			if err := s.call(ctx, "PUT", "/services/"+esc(p[0]), api.ServiceInput{Name: p[0], Version: v.Version, Spec: v.Spec}, &v); err != nil {
				return err
			}
		}
		fmt.Println(priceText(v.Spec.Price))
		return nil
	})})

	register(command{"service rm", "名称", "删除服务，不影响部署", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/services/"+esc(p[0]), nil, nil)
	})})

	var svcs, owner, project, endUsers, priority string
	var mine bool
	var days int
	var usage quotaFlag
	own := func(f *flag.FlagSet) { f.BoolVar(&mine, "mine", false, "自己的个人密钥") }
	keys := func() string {
		if mine {
			return "/me/api-keys"
		}
		return "/api-keys"
	}
	register(command{"key create", "名称 [--mine [--days 90]] [--project 项目] [--services 服务,服务] [--usage-quota 额度] [--end-users plain|hash] [--priority low]", "创建 API 密钥，明文只显示一次", remote(1, 1, func(f *flag.FlagSet) {
		own(f)
		f.IntVar(&days, "days", 0, "个人密钥多少天有效，最多 365，默认 90")
		f.StringVar(&svcs, "services", "", "能访问哪些服务，默认是项目里的全部服务")
		f.StringVar(&project, "project", "", "所属项目")
		f.StringVar(&owner, "owner", "", "归属人；个人密钥就是自己，不用写")
		f.Var(&usage, "usage-quota", "这把密钥的"+quotaUsage)
		f.StringVar(&endUsers, "end-users", "", "按最终用户统计用量：plain 原样记下标识，hash 只记哈希；默认不统计")
		f.StringVar(&priority, "priority", "", "排队时谁先处理：high、normal 或 low，默认 normal；只有管理员能设 high")
	}, func(ctx context.Context, s *session, p []string) error {
		var services []string
		if svcs != "" {
			services = strings.Split(svcs, ",")
		}
		var in any = api.ApiKeyInput{Name: p[0], Project: project, Owner: owner, Services: services, Quota: usage.Quota, EndUsers: api.EndUsers(endUsers), Priority: api.KeyPriority(priority)}
		switch {
		case mine && owner != "":
			return errors.New("个人密钥归你自己，不能写 --owner")
		case mine && endUsers != "":
			return errors.New("--end-users 只用在应用密钥上，不能和 --mine 一起写")
		case mine && priority != "":
			return errors.New("--priority 只用在应用密钥上，不能和 --mine 一起写。个人密钥的请求优先级由项目管理员改")
		case mine:
			in = api.MyApiKeyInput{Name: p[0], Project: project, Services: services, Days: days, Quota: usage.Quota}
		case days != 0:
			return errors.New("--days 只用在个人密钥上，要和 --mine 一起写")
		}
		var k api.ApiKeyCreated
		if err := s.call(ctx, "POST", keys(), in, &k); err != nil {
			return err
		}
		fmt.Println(k.Key)
		return nil
	})})
	register(command{"key ls", "[--mine]", "列出 API 密钥", remote(0, 0, own, func(ctx context.Context, s *session, _ []string) error {
		var ks []api.ApiKey
		if err := s.call(ctx, "GET", keys(), nil, &ks); err != nil {
			return err
		}
		table("编号\t名称\t项目\t前缀\t服务\t归属人\t种类\t请求优先级\t状态\t有效期\t今日请求\t已用额度\t最近使用", func(add func(...any)) {
			for _, k := range ks {
				kind, state, until, used := "应用", "可用", "长期", ""
				if k.Person != "" {
					kind = "个人"
				}
				if k.ExpiresAt != nil {
					until = k.ExpiresAt.Local().Format(time.DateOnly)
				}
				if k.LastUsedAt != nil {
					used = since(*k.LastUsedAt)
				}
				switch {
				case k.Revoked:
					state = "已吊销"
				case k.ExpiresAt != nil && k.ExpiresAt.Before(time.Now()):
					state = "已过期"
				case k.Paused != "":
					state = "已暂停：" + k.Paused
				}
				add(k.Id, k.Name, k.Project, k.Prefix, strings.Join(k.Services, ","), k.Owner, kind, priorityNames[k.Priority], state, until, k.RequestsToday, quotaCell(k.Quota, k.QuotaUsed), used)
			}
		})
		return nil
	})})
	register(command{"key renew", "编号 [--days 90]", "给自己的个人密钥续期，密钥不变", remote(1, 1, func(f *flag.FlagSet) {
		f.IntVar(&days, "days", 0, "从现在起多少天有效，最多 365，默认 90")
	}, func(ctx context.Context, s *session, p []string) error {
		var k api.ApiKey
		if err := s.call(ctx, "POST", "/me/api-keys/"+esc(p[0])+"/renew", api.ApiKeyRenew{Days: days}, &k); err != nil {
			return err
		}
		if k.ExpiresAt != nil {
			fmt.Println("有效期到 " + k.ExpiresAt.Local().Format(time.DateOnly))
		}
		return nil
	})})
	register(command{"key revoke", "编号 [--mine]", "吊销 API 密钥", remote(1, 1, own, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", keys()+"/"+esc(p[0]), nil, nil)
	})})

	var typ, registry, username string
	register(command{"secret set", "名称 [--type token] [--project 项目]", "创建或轮换凭据，值从标准输入读", remote(1, 1, func(f *flag.FlagSet) {
		f.StringVar(&typ, "type", "token", "token、registry、ca 或 opaque")
		f.StringVar(&project, "project", "", "所属项目；轮换时不用写")
		f.StringVar(&registry, "registry", "", "镜像仓库地址")
		f.StringVar(&username, "username", "", "镜像仓库用户名")
	}, func(ctx context.Context, s *session, p []string) error {
		v, err := secretValue(typ)
		if err != nil {
			return err
		}
		return s.call(ctx, "PUT", "/secrets/"+esc(p[0]), api.SecretInput{Project: project, Type: api.SecretType(typ), Value: v, Registry: registry, Username: username}, nil)
	})})
	register(command{"secret ls", "", "列出凭据的名字", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var xs []api.Secret
		if err := s.call(ctx, "GET", "/secrets", nil, &xs); err != nil {
			return err
		}
		table("名称\t项目\t类型\t仓库\t更新", func(add func(...any)) {
			for _, x := range xs {
				add(x.Name, x.Project, x.Type, x.Registry, since(x.UpdatedAt))
			}
		})
		return nil
	})})

	var file string
	var yes, dry bool
	register(command{"apply", "-f 文件", "创建或更新；先显示差异，确认后才执行", remote(0, 0, func(f *flag.FlagSet) {
		f.StringVar(&file, "f", "", "YAML 文件；- 表示标准输入")
		f.BoolVar(&yes, "yes", false, "不询问，直接执行")
		f.BoolVar(&dry, "dry-run", false, "只显示差异")
		f.BoolVar(&down, "allow-downtime", false, "只有 1 个副本且资源不够时，允许先停后起")
	}, func(ctx context.Context, s *session, _ []string) error { return apply(ctx, s, file, yes, dry, down) })})
	var watch bool
	var object string
	register(command{"events", "[--object 对象] [-f]", "查看事件", remote(0, 0, func(f *flag.FlagSet) {
		f.BoolVar(&watch, "f", false, "持续跟随")
		f.StringVar(&object, "object", "", "例如 deployment/demo、node/gpu-01")
	}, func(ctx context.Context, s *session, _ []string) error { return events(ctx, s, object, watch) })})
	var q requestQuery
	register(command{"requests", "[编号] [--kind failed|slow] [--service 服务] [--deployment 部署] [--key 密钥编号] [--since 24h]", "查失败的和慢的请求", remote(0, 1, q.flags, q.run)})
}

func secretValue(typ string) (string, error) {
	if typ == "ca" { // 证书有多行
		b, err := io.ReadAll(os.Stdin)
		return string(b), err
	}
	return askSecret("值：")
}

// job 启动节点操作并等它结束。
func job(ctx context.Context, s *session, name string, in api.NodeAction, result func(*api.Node) []api.CheckResult) error {
	var n api.Node
	if err := s.call(ctx, "POST", "/nodes/"+esc(name)+"/actions", in, &n); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "正在执行…")
	for n.Busy != "" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		n = api.Node{}
		if err := s.call(ctx, "GET", "/nodes/"+esc(name), nil, &n); err != nil {
			return err
		}
	}
	if result == nil {
		return events(ctx, s, "node/"+name, false)
	}
	bad := 0
	table("检查\t对象\t结果\t说明\t怎么处理", func(add func(...any)) {
		for _, c := range result(&n) {
			r := "通过"
			if c.Skipped {
				r = "跳过"
			} else if !c.Ok {
				r = "不通过"
				bad++
			}
			add(c.Name, c.Target, r, c.Message, c.Fix)
		}
	})
	if bad > 0 {
		return fmt.Errorf("%d 项不通过", bad)
	}
	return nil
}

// readInput 读文件；- 表示标准输入。
func readInput(file string) ([]byte, error) {
	if file == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(file)
}

func apply(ctx context.Context, s *session, file string, yes, dry, down bool) error {
	if file == "" {
		return errUsage
	}
	if file == "-" && !yes && !dry {
		return errors.New("从标准输入读 YAML 时没法再询问，请加 --yes 或 --dry-run")
	}
	b, err := readInput(file)
	if err != nil {
		return err
	}
	in := api.ApplyInput{Yaml: string(b), DryRun: true, AllowDowntime: down}
	var r api.ApplyResult
	if err := s.call(ctx, "POST", "/apply", in, &r); err != nil {
		return err
	}
	changed := false
	for _, i := range r.Items {
		fmt.Printf("%s %s：%s\n", i.Kind, i.Name, map[api.ApplyItemAction]string{"create": "新建", "update": "修改", "unchanged": "没有变化"}[i.Action])
		if i.Action != "unchanged" {
			changed = true
		}
		if i.Action == "update" {
			for _, c := range i.Changes {
				fmt.Printf("  %s：%s → %s\n", c.Field, orNone(c.From), orNone(c.To))
			}
		}
		if i.RollsOut {
			fmt.Println("  会触发滚动更新，所有副本都会重新加载模型")
		}
		for _, w := range i.Warnings {
			fmt.Println("  注意：" + w)
		}
	}
	if !changed || dry {
		return nil
	}
	if err := confirm(yes, "执行这些变化吗？"); err != nil {
		return err
	}
	in.DryRun = false
	if err := s.call(ctx, "POST", "/apply", in, &r); err != nil {
		return err
	}
	for _, i := range r.Items {
		for _, w := range i.Warnings {
			fmt.Fprintln(os.Stderr, "注意："+w)
		}
	}
	fmt.Println("已生效")
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "（无）"
	}
	return s
}

func logs(ctx context.Context, s *session, name, replica string, tail int, follow bool) error {
	q := url.Values{"tail": {strconv.Itoa(tail)}, "follow": {strconv.FormatBool(follow)}}
	if replica != "" {
		q.Set("replica", replica)
	}
	c, resp, err := websocket.Dial(ctx, "wss"+strings.TrimPrefix(s.Server, "https")+"/api/v1/deployments/"+esc(name)+"/logs?"+q.Encode(), //nolint:bodyclose // 握手成功后由 c 关闭，失败时库已读完
		&websocket.DialOptions{HTTPClient: s.http(0), Subprotocols: []string{"yaihub", "bearer." + s.Token}})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("没有部署 %q", name)
		}
		return err
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(4 << 20)
	for {
		_, b, err := c.Read(ctx)
		if websocket.CloseStatus(err) == websocket.StatusNormalClosure || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		var l api.LogLine
		if json.Unmarshal(b, &l) == nil {
			fmt.Printf("%s/%d | %s\n", l.Replica, l.Member, l.Text)
		}
	}
}

func events(ctx context.Context, s *session, object string, watch bool) error {
	show := func(e api.Event) {
		fmt.Printf("%s  %-8s  %-24s  %s\n", e.Time.Local().Format("01-02 15:04:05"), e.Level, e.Object, e.Message)
	}
	q := url.Values{"object": {object}, "limit": {"50"}}
	var es []api.Event
	if err := s.call(ctx, "GET", "/events?"+q.Encode(), nil, &es); err != nil {
		return err
	}
	for i := len(es) - 1; i >= 0; i-- {
		show(es[i])
	}
	if !watch {
		return nil
	}
	q.Set("watch", "true")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.Server+"/api/v1/events?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	resp, err := s.http(0).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return sse(resp.Body, func(b []byte) {
		var e api.Event
		if json.Unmarshal(b, &e) == nil {
			show(e)
		}
	})
}

var priorityNames = map[api.KeyPriority]string{api.PriorityHigh: "高", api.PriorityNormal: "普通", api.PriorityLow: "低"}

// runLimit 看或改每个副本同时处理几个请求。
func runLimit(ctx context.Context, s *session, p []string) error {
	var d api.Deployment
	if err := s.call(ctx, "GET", "/deployments/"+esc(p[0]), nil, &d); err != nil {
		return err
	}
	if len(p) == 2 {
		n, err := strconv.Atoi(p[1])
		if err != nil {
			return errUsage
		}
		if err := s.call(ctx, "PUT", "/deployments/"+esc(p[0]), api.DeploymentInput{Name: p[0], Version: d.Version, Spec: d.Spec, AllowDowntime: d.AllowDowntime, MaxInflight: &n}, &d); err != nil {
			return err
		}
	}
	if d.MaxInflight == 0 {
		fmt.Println("不限，请求全部直接转给引擎")
	} else {
		fmt.Printf("每个副本同时处理 %d 个请求，超过的在网关排队\n", d.MaxInflight)
	}
	var c api.DeploymentCapacity
	if err := s.call(ctx, "GET", "/deployments/"+esc(p[0])+"/capacity", nil, &c); err != nil {
		return err
	}
	switch a := c.MaxInflight; {
	case a == nil:
		fmt.Println("没有建议值：还没有容量档案。压测一次就有：yaihub bench run " + p[0])
	case a.Value == 0:
		fmt.Println("没有建议值：" + a.Message)
	default:
		fmt.Printf("建议 %d，来自 %s 的压测 %s\n", a.Value, a.MeasuredAt.Local().Format(time.DateOnly), a.BenchmarkId)
	}
	return nil
}

// autoscaleFlags 是 deploy autoscale 的参数。没有写的保持原样。
type autoscaleFlags struct {
	fs                   *flag.FlagSet
	min, max, perReplica int
	target               float64
	schedules            []api.AutoscaleSchedule
	off                  bool
}

func (x *autoscaleFlags) add(f *flag.FlagSet) {
	x.fs, x.schedules = f, nil
	f.IntVar(&x.min, "min", 1, "最少几个副本，1 以上")
	f.IntVar(&x.max, "max", 0, "最多几个副本")
	f.IntVar(&x.perReplica, "per-replica", 0, "每个副本适合同时处理几个请求；0 表示用 deploy limit 设的上限，再没有就用压测得出的安全并发")
	f.Float64Var(&x.target, "target", 0.7, "希望平时用到几成，0 到 1")
	f.Func("schedule", "到点调整最少几个，例如 \"0 8 * * 1-5=4\" 是工作日 8:00 起最少 4 个；可以写多次，会换掉原来的全部；none 表示清空", func(v string) error {
		if v == "none" {
			x.schedules = nil
			return nil
		}
		when, n, ok := strings.Cut(v, "=")
		least, err := strconv.Atoi(strings.TrimSpace(n))
		if !ok || err != nil {
			return errors.New("应写成 分 时 日 月 星期=个数")
		}
		x.schedules = append(x.schedules, api.AutoscaleSchedule{Cron: strings.TrimSpace(when), Min: least})
		return nil
	})
	f.BoolVar(&x.off, "off", false, "关掉，副本数停在现在的个数")
}

func (x *autoscaleFlags) run(ctx context.Context, s *session, p []string) error {
	var d api.Deployment
	if err := s.call(ctx, "GET", "/deployments/"+esc(p[0]), nil, &d); err != nil {
		return err
	}
	if x.fs.NFlag() > 0 {
		a := api.Autoscale{Min: x.min}
		if d.Autoscale != nil {
			a = *d.Autoscale
		}
		x.fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "min":
				a.Min = x.min
			case "max":
				a.Max = x.max
			case "per-replica":
				a.PerReplica = x.perReplica
			case "target":
				a.Target = x.target
			case "schedule":
				a.Schedules = x.schedules
			}
		})
		if x.off {
			a = api.Autoscale{} // 上限是 0 就是关掉
		} else if a.Max == 0 {
			return errors.New("要写 --max：最多几个副本")
		}
		if err := s.call(ctx, "PUT", "/deployments/"+esc(p[0]), api.DeploymentInput{Name: p[0], Version: d.Version, Spec: d.Spec, AllowDowntime: d.AllowDowntime, Autoscale: &a}, &d); err != nil {
			return err
		}
	}
	a := d.Autoscale
	if a == nil {
		fmt.Printf("没有打开，固定 %d 个副本\n", d.Replicas)
		return nil
	}
	fmt.Printf("自动，%d–%d 个；现在 %d 个，就绪 %d 个\n", a.Min, a.Max, d.Replicas, d.Ready)
	for _, c := range a.Schedules {
		fmt.Printf("  %s 起最少 %d 个\n", c.Cron, c.Min)
	}
	now := d.Autoscaling
	if now == nil {
		fmt.Println("还没有负载数据，过半分钟再看")
		return nil
	}
	if now.PerReplica > 0 {
		fmt.Printf("最近 1 分钟平均：正在处理 %.1f 个，排队 %.1f 个。按%s，每个副本处理 %.1f 个，需要 %d 个副本\n", now.Inflight, now.Queued, autoscaleBasis[now.Basis], now.PerReplica, now.Needed)
	}
	if now.NextAt != nil {
		fmt.Printf("下一次到点：%s，最少 %d 个\n", now.NextAt.Local().Format("2006-01-02 15:04"), now.NextMin)
	}
	for _, m := range []string{now.Paused, now.Short, now.Note} {
		if m != "" {
			fmt.Println(m)
		}
	}
	return nil
}

var autoscaleBasis = map[string]string{"perReplica": "设定的值", "maxInflight": "同时处理的上限", "profile": "容量档案"}

func queueText(sp *api.ServiceSpec) string {
	n := "和部署能同时处理的总数一样多"
	if sp.MaxQueue != nil {
		if *sp.MaxQueue == 0 {
			return "不排队：副本都满了就马上拒绝"
		}
		n = fmt.Sprintf("%d 个", *sp.MaxQueue)
	}
	return fmt.Sprintf("最多排队：%s；最多排 %s", n, cmp.Or(sp.QueueTimeout, "10s"))
}
