// SPDX-License-Identifier: Apache-2.0

package node

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
)

// 数据目录的结构：
//
//	identity.json     节点身份：地址、名字、证书和私钥
//	policy.yaml       部署策略，只由节点管理员修改
//	state/            清单、成员状态、镜像记录
//	models/           模型缓存
type dirs struct{ root string }

func (d dirs) identity() string { return filepath.Join(d.root, "identity.json") }
func (d dirs) policy() string   { return filepath.Join(d.root, "policy.yaml") }
func (d dirs) state(n string) string {
	return filepath.Join(d.root, "state", n)
}
func (d dirs) models() string { return filepath.Join(d.root, "models") }

func (d dirs) init() error {
	for _, p := range []string{d.root, d.models()} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			return err
		}
	}
	return os.MkdirAll(filepath.Join(d.root, "state"), 0o700)
}

// writeFile 先写临时文件再改名，断电也不会留下半个文件。
func writeFile(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func writeJSON(path string, v any, mode os.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, b, mode)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s 损坏：%w", path, err)
	}
	return nil
}

// Identity 是节点加入后的身份。
type Identity struct {
	Server string `json:"server"`
	Name   string `json:"name"`
	Cert   string `json:"cert"`
	Key    string `json:"key"`
	CA     string `json:"ca"`
	// TokenHash 是加入时用过的令牌的哈希，用来分辨启动命令里是不是换了新令牌。
	TokenHash string `json:"tokenHash,omitempty"`
}

// memberKey 标识一个成员。
type memberKey struct {
	Replica string
	Rank    int32
}

func (k memberKey) String() string { return fmt.Sprintf("%s/%d", k.Replica, k.Rank) }

// memberState 是需要跨重启保留的成员状态。
type memberState struct {
	Generation int32          `json:"generation"`
	Epoch      uint64         `json:"epoch"` // 最近一次把它列入清单的纪元
	EngineKey  string         `json:"engineKey"`
	Port       int            `json:"port"`
	DistPort   int            `json:"distPort"`
	Bind       string         `json:"bind"`    // 引擎监听的地址
	Address    string         `json:"address"` // 上报给网关的地址
	Attempt    int            `json:"attempt"`
	Failed     bool           `json:"failed"`
	NoRetry    bool           `json:"noRetry,omitempty"` // 失败原因重试也不会消失
	Ready      bool           `json:"ready"`
	Command    string         `json:"command"`
	Diagnosis  *api.Diagnosis `json:"diagnosis,omitempty"`
	Message    string         `json:"message,omitempty"`
	ColdStart  float64        `json:"coldStart,omitempty"`
	ReadyAt    int64          `json:"readyAt,omitempty"`
	StartedAt  int64          `json:"startedAt,omitempty"`
}

type imageRecord struct {
	LastUsed time.Time `json:"lastUsed"`
	Derived  bool      `json:"derived,omitempty"`
	// Pulled 表示镜像是平台拉取的；只有平台拉取或构建的镜像才会被自动清理。
	Pulled bool `json:"pulled,omitempty"`
}

// store 保存节点代理自己的状态；每次修改立即落盘。
type store struct {
	d  dirs
	mu sync.Mutex

	members map[string]*memberState
	images  map[string]imageRecord
	devices []api.Device
	control controlTerm
	guarded guardedPorts
}

// guardedPorts 是防火墙正在保护的端口区间。换区间时要先确认里面没有平台以外的程序。
type guardedPorts struct {
	Replica string `json:"replica"`
	Dist    string `json:"dist"`
}

func (s *store) guardedPorts() guardedPorts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guarded
}

func (s *store) setGuarded(g guardedPorts) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guarded == g {
		return
	}
	s.guarded = g
	if err := writeJSON(s.d.state("ports.json"), g, 0o600); err != nil {
		slog.Error("保存端口区间失败", "err", err)
	}
}

// controlTerm 是见过的最新的主控制面任期。备用实例接任后令牌变大，旧主的消息据此拒绝。
type controlTerm struct {
	Epoch   uint64 `json:"epoch"`
	Fencing uint64 `json:"fencing"`
}

// observeTerm 记下任期；同一纪元里任期倒退时返回假。令牌为 0 表示旧版控制面，不检查。
func (s *store) observeTerm(epoch, fencing uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := controlTerm{epoch, fencing}
	switch {
	case fencing == 0 || next == s.control:
		return true
	case epoch == s.control.Epoch && fencing < s.control.Fencing:
		return false
	}
	s.control = next
	if err := writeJSON(s.d.state("control.json"), next, 0o600); err != nil {
		slog.Error("保存控制面任期失败", "err", err)
	}
	return true
}

func openStore(d dirs) (*store, error) {
	s := &store{d: d, members: map[string]*memberState{}, images: map[string]imageRecord{}}
	for name, v := range map[string]any{"members.json": &s.members, "images.json": &s.images, "devices.json": &s.devices, "control.json": &s.control, "ports.json": &s.guarded} {
		if err := readJSON(d.state(name), v); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return s, nil
}

func (s *store) member(k memberKey) (memberState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[k.String()]
	if m == nil {
		return memberState{}, false
	}
	return *m, true
}

// updateMember 修改成员状态并落盘。
func (s *store) updateMember(k memberKey, fn func(*memberState)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[k.String()]
	if m == nil {
		m = &memberState{}
		s.members[k.String()] = m
	}
	fn(m)
	return writeJSON(s.d.state("members.json"), s.members, 0o600)
}

func (s *store) dropMember(k memberKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.members, k.String())
	return writeJSON(s.d.state("members.json"), s.members, 0o600)
}

// ports 返回其他成员占着的端口。
func (s *store) ports(except memberKey) map[int]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[int]bool{}
	for k, m := range s.members {
		if k != except.String() && !m.Failed {
			out[m.Port] = true
			markDist(out, m.DistPort)
		}
	}
	return out
}

func (s *store) touchImage(ref string, pulled, derived bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.images[ref]
	s.images[ref] = imageRecord{LastUsed: time.Now(), Derived: derived || old.Derived, Pulled: pulled || old.Pulled}
	_ = writeJSON(s.d.state("images.json"), s.images, 0o600)
}

func (s *store) dropImage(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.images, ref)
	_ = writeJSON(s.d.state("images.json"), s.images, 0o600)
}

func (s *store) imageRecords() map[string]imageRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]imageRecord, len(s.images))
	for k, v := range s.images {
		out[k] = v
	}
	return out
}

func (s *store) knownDevices() []api.Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.devices)
}

func (s *store) saveDevices(ds []api.Device) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices = ds
	_ = writeJSON(s.d.state("devices.json"), ds, 0o600)
}

func (s *store) saveManifest(m *pb.Manifest) error {
	b, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	// 清单里有启动容器所需的凭据，只有 root 能读。
	return writeFile(s.d.state("manifest.pb"), b, 0o600)
}

func (s *store) loadManifest() (*pb.Manifest, error) {
	b, err := os.ReadFile(s.d.state("manifest.pb"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m pb.Manifest
	if err := proto.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("本地保存的清单损坏：%w", err)
	}
	return &m, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// redactKeys 去掉文字里出现的引擎密钥。
func (s *store) redactKeys(t string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.members {
		if m.EngineKey != "" {
			t = strings.ReplaceAll(t, m.EngineKey, "$ENGINE_KEY")
		}
	}
	return t
}
