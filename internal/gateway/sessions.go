// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

const (
	// closeAhead 是在排空期限之前多久发关闭通知，要赶在控制面停容器之前。
	closeAhead = 2 * time.Second
	// closeWait 是发出关闭通知后等对方应答的时间。
	closeWait   = time.Second
	wsGoingAway = 1001
	wsClose     = 8
)

var (
	errGoingAway   = errors.New("副本停止服务，已通知调用方")
	errReplicaGone = errors.New("副本没有说再见就断开了")
)

// frames 跟踪 WebSocket 数据里帧的边界，不复制内容。
type frames struct {
	head [10]byte
	n    int    // 已收到的帧头字节数
	left uint64 // 这一帧还没到的内容
	bye  bool   // 见过关闭帧
}

// feed 处理一段数据，返回其中最后一个完整帧结束的位置；没有时返回 -1。
func (f *frames) feed(b []byte) int {
	last := -1
	for i := 0; i < len(b); {
		if f.left > 0 {
			n := min(f.left, uint64(len(b)-i))
			i += int(n) //nolint:gosec // 不超过 len(b)
			if f.left -= n; f.left == 0 {
				last = i
			}
			continue
		}
		f.head[f.n] = b[i]
		f.n++
		i++
		need := 2
		if f.n >= 2 {
			switch f.head[1] & 0x7f {
			case 126:
				need = 4
			case 127:
				need = 10
			}
		}
		if f.n < need {
			continue
		}
		f.bye = f.bye || f.head[0]&0x0f == wsClose
		switch need {
		case 2:
			f.left = uint64(f.head[1] & 0x7f)
		case 4:
			f.left = uint64(binary.BigEndian.Uint16(f.head[2:]))
		default:
			f.left = binary.BigEndian.Uint64(f.head[2:])
		}
		if f.n = 0; f.left == 0 {
			last = i
		}
	}
	return last
}

func (f *frames) whole() bool { return f.n == 0 && f.left == 0 }

// wsSession 是一个实时会话。副本方向的数据都经过 write，这样能在两帧之间插入关闭通知。
type wsSession struct {
	down    net.Conn
	replica string
	service string
	end     chan<- error

	mu     sync.Mutex
	frames frames
	notice []byte // 等着发送的关闭帧
	closed bool
	leaves bool // 调用方先要求关闭

	timer *time.Timer
}

func (s *wsSession) write(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil // 关闭通知之后不能再发数据
	}
	at := s.frames.feed(b)
	if s.notice != nil && at >= 0 {
		b, s.closed = append(b[:at:at], s.notice...), true
	}
	_, err := s.down.Write(b)
	return err
}

func (s *wsSession) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaves = true
}

// goodbye 判断会话是不是正常结束的：有一方发过关闭帧。
func (s *wsSession) goodbye() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leaves || s.notice != nil || s.frames.bye
}

// close 发出关闭通知，等对方应答后断开。
func (s *wsSession) close(reason string) { s.closeWith(wsGoingAway, reason) }

func (s *wsSession) closeWith(code uint16, reason string) {
	for len(reason) > 120 {
		reason = reason[:len(reason)-3]
	}
	body := append(binary.BigEndian.AppendUint16(nil, code), reason...)
	frame := append([]byte{0x80 | wsClose, byte(len(body))}, body...) //nolint:gosec // 上面已截短到 125 字节以内
	time.AfterFunc(closeWait, func() {
		select {
		case s.end <- errGoingAway:
		default:
		}
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.notice != nil {
		return
	}
	if s.notice = frame; s.frames.whole() {
		s.closed = true
		_ = s.down.SetWriteDeadline(time.Now().Add(closeWait))
		_, _ = s.down.Write(frame)
	}
}

// sessionBook 记着正在进行的会话，副本排空到期时通知它们。
type sessionBook struct {
	mu       sync.Mutex
	open     map[*wsSession]bool
	deadline map[string]time.Time // 正在排空的副本
	now      func() time.Time
}

func newSessionBook() *sessionBook {
	return &sessionBook{open: map[*wsSession]bool{}, deadline: map[string]time.Time{}, now: time.Now}
}

// add 登记一个会话，返回注销函数。
func (b *sessionBook) add(s *wsSession) func() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open[s] = true
	b.schedule(s)
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.open, s)
		if s.timer != nil {
			s.timer.Stop()
		}
	}
}

const drainReason = "副本正在停止，请重新连接"

func (b *sessionBook) schedule(s *wsSession) {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if d, ok := b.deadline[s.replica]; ok {
		s.timer = time.AfterFunc(max(0, d.Sub(b.now())-closeAhead), func() { s.close(drainReason) })
	}
}

// update 按新的副本列表更新期限。排空中的副本从列表里消失时，会话马上收到通知；
// 其他副本消失不影响已有会话，连接断开时自然结束。
func (b *sessionBook) update(deps []*pb.GwDeployment) {
	b.mu.Lock()
	defer b.mu.Unlock()
	old, listed := b.deadline, map[string]bool{}
	b.deadline = map[string]time.Time{}
	for _, d := range deps {
		for _, r := range d.Replicas {
			listed[r.Id] = true
			if r.State != stateReady && r.DrainDeadlineUnixMs > 0 {
				b.deadline[r.Id] = time.UnixMilli(r.DrainDeadlineUnixMs)
			}
		}
	}
	for id := range old {
		if !listed[id] {
			b.deadline[id] = time.Unix(0, 0) // 已经到期；不用零值，它相减会溢出
		}
	}
	for s := range b.open {
		if !b.deadline[s.replica].Equal(old[s.replica]) || (!listed[s.replica] && s.timer == nil) {
			b.schedule(s)
		}
	}
	for id := range b.deadline { // 已经消失又没有会话的不用再记
		if !listed[id] && !b.busy(id) {
			delete(b.deadline, id)
		}
	}
}

func (b *sessionBook) busy(replica string) bool {
	for s := range b.open {
		if s.replica == replica {
			return true
		}
	}
	return false
}

// closeAll 在网关退出时通知全部会话，并等它们结束。
func (b *sessionBook) closeAll(reason string) {
	b.mu.Lock()
	for s := range b.open {
		go s.close(reason)
	}
	b.mu.Unlock()
	for end := time.Now().Add(2 * closeWait); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		b.mu.Lock()
		n := len(b.open)
		b.mu.Unlock()
		if n == 0 {
			return
		}
	}
}

// counts 按副本和服务统计本网关的会话数。
func (b *sessionBook) counts() (replicas, services map[string]int32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	replicas, services = map[string]int32{}, map[string]int32{}
	for s := range b.open {
		replicas[s.replica]++
		if s.service != "" {
			services[s.service]++
		}
	}
	return replicas, services
}
