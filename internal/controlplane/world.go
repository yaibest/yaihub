// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// World 是一次调和看到的整个集群。调度和编排只读写 World，不访问数据库，便于测试。
type World struct {
	Now         time.Time
	Settings    api.GlobalSettings
	Nodes       map[string]*Node
	Deployments []*Deployment
	Replicas    []*Replica
	// Cached 记录节点上完整的模型缓存：节点 → 模型。
	Cached map[string]map[string]bool
	// Inflight 是全部网关上报的在途请求数之和；没有上报的副本不在表里。
	Inflight map[string]int
	Gateways int
	// 下面三项只在有部署打开了自动扩缩时才填，见 loadDemand。
	Queued   map[string]float64 // 部署 → 正在排队的请求
	Away     int                // 断开了、又没有正常退出的网关
	Held     map[string]string  // 部署 → 正在做什么，所以先不加减
	Projects map[string]*Project
	// ServiceProject 是服务所在的项目，生成网关快照时填。
	ServiceProject map[string]string
	Services       []service

	reserved map[string]reservation // 设备 → 预留它的等待中副本
}

// Node 是数据库里的一行加上它的设备。
type Node struct {
	Name            string            `db:"name"`
	Version         int64             `db:"version"`
	State           api.NodeState     `db:"state"`
	Cordoned        bool              `db:"cordoned"`
	Draining        bool              `db:"draining"`
	Maintenance     bool              `db:"maintenance"`
	Pool            string            `db:"pool"`
	Labels          map[string]string `db:"labels"`
	Settings        api.EnvSettings   `db:"settings"`
	DataAddress     string            `db:"data_address"`
	DataOverride    string            `db:"data_address_override"`
	Inventory       api.Inventory     `db:"inventory"`
	LastSeen        *time.Time        `db:"last_seen"`
	LostAt          *time.Time        `db:"lost_at"`
	MigrateAfter    *time.Time        `db:"migrate_after"`
	Busy            string            `db:"busy"`
	ManifestVersion int64             `db:"manifest_version"`

	Devices []*Device
	// PoolSettings 是所在资源池的环境配置，由 attachPools 填。
	PoolSettings api.EnvSettings
	dirty        bool
}

// Device 是一张加速卡。
type Device struct {
	Node         string           `db:"node"`
	UUID         string           `db:"uuid"`
	Index        int              `db:"idx"`
	Info         api.Device       `db:"info"`
	Health       api.DeviceHealth `db:"health"`
	HealthReason string           `db:"health_reason"`
	ManualFault  bool             `db:"manual_fault"`
	Missing      bool             `db:"missing"`

	other     int64 // 平台外占用
	measuring bool  // 节点刚连上，平台外占用还没报上来
}

// Broken 表示卡上的副本必须迁走。
func (d *Device) Broken() bool {
	return d.Missing || d.ManualFault || d.Health == api.DeviceFaulty
}

// Deployment 是部署和它的全部修订。
type Deployment struct {
	Name          string  `db:"name"`
	Version       int64   `db:"version"`
	Want          int     `db:"replicas"`
	Revision      int     `db:"revision"`
	Color         int     `db:"color"`
	AllowDowntime bool    `db:"allow_downtime"`
	Deleting      bool    `db:"deleting"`
	Kind          string  `db:"kind"`
	Vision        *bool   `db:"vision"`
	Project       string  `db:"project"`
	ColdStart     float64 `db:"cold_start"`
	NearLimit     string  `db:"near_limit"`
	Priority      int     `db:"priority"`
	Warm          int     `db:"warm_standby"`
	MaxInflight   int     `db:"max_inflight"`
	// Autoscale 不为空时，Want 由主控制面在上下限之间调整。
	Autoscale *api.Autoscale `db:"autoscale"`
	Stopped   bool           `db:"stopped"`
	CreatedAt time.Time      `db:"created_at"`
	UpdatedAt time.Time      `db:"updated_at"`

	Revisions map[int]*Revision
	// Blocked 说明滚动更新为什么停着，不落库。
	Blocked string
	gone    bool

	per     float64 // 自动扩缩按每个副本处理几个请求算，0 表示不知道
	perFrom string
	scaled  bool // 这一轮改了 Want

	saved *scaleSettings // 停着时，启动后要恢复的设置
}

// scaleSettings 是决定跑几个副本的设置。
type scaleSettings struct {
	want, warm int
	autoscale  *api.Autoscale
}

// pause 让停着的部署按 0 个副本算，原来的设置收在 saved 里，只给人看。
func (d *Deployment) pause() {
	if d.Stopped {
		d.saved = &scaleSettings{d.Want, d.Warm, d.Autoscale}
		d.Want, d.Warm, d.Autoscale = 0, 0, nil
	}
}

// Revision 是部署配置的不可变快照。
type Revision struct {
	Deployment string                `db:"deployment"`
	Number     int                   `db:"number"`
	Spec       api.DeploymentSpec    `db:"spec"`
	Input      api.DeploymentSpec    `db:"input_spec"`
	Engine     api.EngineVersionSpec `db:"engine_spec"`
	EngineYAML string                `db:"engine_yaml"`
	Image      string                `db:"image"`
	ModelID    string                `db:"model_id"`
	CreatedBy  string                `db:"created_by"`

	// Project 是部署所在的项目，由 loadProjects 填。
	Project   *Project
	CreatedAt time.Time `db:"created_at"`
}

// Replica 是副本和它的成员。
type Replica struct {
	ID            string           `db:"id"`
	Deployment    string           `db:"deployment"`
	Index         int              `db:"idx"`
	Revision      int              `db:"revision"`
	State         api.ReplicaState `db:"state"`
	Reason        string           `db:"reason"`
	Diagnosis     *api.Diagnosis   `db:"diagnosis"`
	Generation    int              `db:"generation"`
	Replaces      string           `db:"replaces"`
	AvoidDevices  []string         `db:"avoid_devices"`
	PlaceReasons  []string         `db:"place_reasons"`
	CreatedAt     time.Time        `db:"created_at"`
	ReadyAt       *time.Time       `db:"ready_at"`
	DrainDeadline *time.Time       `db:"drain_deadline"`
	DrainStarted  *time.Time       `db:"drain_started"`
	// DistPort 是跨节点副本的分布式端口段起点，各成员相同。
	DistPort int `db:"dist_port"`
	// Restarts 是跨节点副本连续整组重启的次数，稳定运行后清零。
	Restarts int `db:"restarts"`
	// Standby 表示温备：已就绪但不接请求。
	Standby bool `db:"standby"`

	Members []*Member

	isNew, dirty, gone, replaceMembers bool
	budgetKnown                        bool
	budget                             int64
}

// Member 是副本中运行在某台节点上的一个引擎容器。
type Member struct {
	ReplicaID   string   `db:"replica_id"`
	Rank        int      `db:"rank"`
	Node        string   `db:"node"`
	Devices     []string `db:"devices"`
	Phase       string   `db:"phase"`
	Progress    float64  `db:"progress"`
	Message     string   `db:"message"`
	Attempt     int      `db:"attempt"`
	Port        int      `db:"port"`
	DistPort    int      `db:"dist_port"`
	Address     string   `db:"address"`
	EngineKey   []byte   `db:"engine_key"`
	ContainerID string   `db:"container_id"`
	Command     string   `db:"command"`
	NodeState   string   `db:"node_state"`
	Generation  int      `db:"generation"`
	NoRetry     bool     `db:"no_retry"`

	Diagnosis *api.Diagnosis `db:"diagnosis"`
}

// holdsDevices 判断副本是否占着设备。失败和等待中的副本不占。
func (r *Replica) holdsDevices() bool {
	switch r.State {
	case api.ReplicaWaiting:
		return false
	case api.ReplicaFailed:
		// 容器确认清掉之前仍算占用，避免新副本撞上没退干净的进程。
		for _, m := range r.Members {
			if m.NodeState != wire.MemberGone {
				return true
			}
		}
		return false
	}
	return true
}

// serving 判断副本是否仍算在部署的副本数里。
func (r *Replica) active() bool {
	return !r.gone && r.State != api.ReplicaDraining && r.State != api.ReplicaStopping
}

// target 是要保持的副本总数，包括温备。
func (d *Deployment) target() int {
	if d.Want == 0 {
		return 0
	}
	return d.Want + d.Warm
}

func (r *Replica) on(node string) bool {
	for _, m := range r.Members {
		if m.Node == node {
			return true
		}
	}
	return false
}

func (w *World) deployment(name string) *Deployment {
	for _, d := range w.Deployments {
		if d.Name == name {
			return d
		}
	}
	return nil
}

func (w *World) byDeployment() map[string][]*Replica {
	out := map[string][]*Replica{}
	for _, r := range w.Replicas {
		out[r.Deployment] = append(out[r.Deployment], r)
	}
	return out
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
