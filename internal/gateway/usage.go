// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	batchSize      = 2000
	flushEvery     = 500 * time.Millisecond
	flushOnline    = time.Second      // 别的网关靠它知道额度用了多少，不能太久
	flushOffline   = 30 * time.Second // 断线时少写几个文件
	maxSpoolBytes  = 256 << 20
	maxSpoolFiles  = 20000
	maxUnacked     = 16
	resendAfter    = 30 * time.Second // 控制面写库最多 15 秒，这么久还没确认就是没存下来
	retryAfter     = 2 * time.Second  // 控制面说了没有存成，过这么久再发
	maxInMemory    = 200_000          // 磁盘写不进去时的上限
	batchExtension = ".usage"
)

// batchFile 是已落盘、还没确认的一批用量。
type batchFile struct {
	id    string
	size  int64
	sent  time.Time // 零值表示还没发
	old   bool      // 上次断开期间攒下的
	spent spending  // 这一批里计入额度的用量
}

// recorder 攒批、落盘、补发用量。控制面确认之后才删除，批次号不变，所以重复发送不会重复计数。
type recorder struct {
	dir     string
	wake    chan struct{} // 有新批次可发
	quotas  *quotaBook
	writing sync.Mutex // 同时只写一批，否则同一批记录会写进两个文件
	mu      sync.Mutex
	records []*pb.RequestRecord
	logs    logBook
	since   time.Time
	files   []*batchFile // 从旧到新
	bytes   int64
	seq     int64
	dropped int64
	online  bool
	now     func() time.Time
}

func newRecorder(dir string) (*recorder, error) {
	r := &recorder{dir: dir, wake: make(chan struct{}, 1), now: time.Now, quotas: newQuotaBook("")}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		id, ok := strings.CutSuffix(e.Name(), batchExtension)
		if !ok {
			_ = os.Remove(filepath.Join(dir, e.Name())) // 没写完的临时文件
			continue
		}
		if i, err := e.Info(); err == nil {
			r.files = append(r.files, &batchFile{id: id, size: i.Size()})
			r.bytes += i.Size()
		}
	}
	slices.SortFunc(r.files, func(a, b *batchFile) int { return cmp.Compare(a.id, b.id) })
	return r, nil
}

// recount 把上次运行留下的批次计入额度。要在知道时区以后调用。
func (r *recorder) recount() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.files {
		if b, err := r.read(f.id); err == nil { // 读不出来的，发送时会报错并丢掉
			f.spent = r.quotas.recount(b.Records, true)
		}
	}
}

func (r *recorder) read(id string) (*pb.UsageBatch, error) {
	b, err := os.ReadFile(r.path(id))
	if err != nil {
		return nil, err
	}
	var out pb.UsageBatch
	return &out, proto.Unmarshal(b, &out)
}

func (r *recorder) path(id string) string { return filepath.Join(r.dir, id+batchExtension) }

// add 记录一个请求。只在内存里追加，不拖慢转发。
func (r *recorder) add(x *pb.RequestRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.touch()
	if len(r.records) >= maxInMemory {
		r.dropped++
		return
	}
	r.records = append(r.records, x)
	r.quotas.add(x)
}

// touch 在攒第一条时开始计时。
func (r *recorder) touch() {
	if len(r.records) == 0 && r.logs.empty() {
		r.since = time.Now()
	}
}

// log 记录一个失败的或慢的请求。
func (r *recorder) log(x *pb.RequestLog) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.touch()
	// 控制面断开很久时，剩下的空间留给用量：用量丢了算不清账，请求记录丢了只是查不到。
	r.logs.add(x, r.now().Unix()/60, r.bytes < maxSpoolBytes/2)
}

// flush 把到期的记录写成批次。force 用于退出前。
func (r *recorder) flush(force bool) {
	r.writing.Lock()
	defer r.writing.Unlock()
	for {
		r.mu.Lock()
		wait := flushOffline
		if r.online {
			wait = flushOnline
		}
		n := len(r.records)
		if (n == 0 && r.logs.empty()) || (!force && n < batchSize && time.Since(r.since) < wait) {
			r.mu.Unlock()
			return
		}
		take := r.records[:min(n, batchSize)]
		logs, omitted := r.logs.requests[:min(len(r.logs.requests), batchSize)], r.logs.omitted
		r.logs.omitted = nil // 写不进去时会放回来
		r.seq++
		id := fmt.Sprintf("%013d-%06d-%s", time.Now().UnixMilli(), r.seq%1_000_000, wire.ReplicaID())
		r.mu.Unlock()

		b, err := proto.Marshal(&pb.UsageBatch{BatchId: id, Records: take, Requests: logs, Omitted: omitted})
		if err == nil {
			err = writeAtomic(r.path(id), b)
		}
		spent := r.quotas.recount(take, false)
		if err != nil {
			slog.Error("保存用量失败，稍后重试；请检查网关数据目录的磁盘空间", "error", err)
			r.mu.Lock()
			r.logs.omitted = append(omitted, r.logs.omitted...)
			r.mu.Unlock()
			return
		}
		r.mu.Lock()
		r.records = slices.Clone(r.records[len(take):])
		r.logs.requests = slices.Clone(r.logs.requests[len(logs):])
		r.files = append(r.files, &batchFile{id: id, size: int64(len(b)), spent: spent})
		r.bytes += int64(len(b))
		for len(r.files) > maxSpoolFiles || r.bytes > maxSpoolBytes {
			slog.Error("控制面断开太久，积压的用量超过上限，丢弃最旧的一批", "batch", r.files[0].id)
			r.remove(0)
		}
		if r.dropped > 0 {
			slog.Error("有用量记录没能保存", "count", r.dropped)
			r.dropped = 0
		}
		r.mu.Unlock()
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

func (r *recorder) remove(i int) {
	f := r.files[i]
	_ = os.Remove(r.path(f.id))
	r.bytes -= f.size
	r.files = slices.Delete(r.files, i, i+1)
}

// connected 切换连接状态；重连后全部未确认的批次重新发送。
func (r *recorder) connected(on bool) {
	if on {
		r.flush(true) // 断开期间的用量都要先交上，控制面才不再替它留额度
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.online = on
	for _, f := range r.files {
		f.sent, f.old = time.Time{}, on
	}
}

// backlog 判断上次断开期间攒下的用量交完没有。
func (r *recorder) backlog() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.files, func(f *batchFile) bool { return f.old })
}

// empty 判断是不是全都交上了。
func (r *recorder) empty() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.records) == 0 && r.logs.empty() && len(r.files) == 0
}

// next 取出下一批要发送的用量，包括发了很久还没确认的；等确认的批次够多时返回空。
func (r *recorder) next() *pb.UsageBatch {
	r.mu.Lock()
	defer r.mu.Unlock()
	unacked := 0
	for i := 0; i < len(r.files); i++ {
		f := r.files[i]
		if !f.sent.IsZero() && r.now().Sub(f.sent) < resendAfter {
			if unacked++; unacked >= maxUnacked {
				return nil
			}
			continue
		}
		out, err := r.read(f.id)
		if err != nil {
			slog.Error("用量批次读不出来，已丢弃", "batch", f.id, "error", err)
			r.remove(i)
			i--
			continue
		}
		f.sent = r.now()
		return out
	}
	return nil
}

// ack 处理控制面对一批用量的答复：没有保存成就马上重发，保存了就删掉。
func (r *recorder) ack(m *pb.UsageAck) {
	at := func() int { return slices.IndexFunc(r.files, func(f *batchFile) bool { return f.id == m.BatchId }) }
	r.mu.Lock()
	i := at()
	var spent spending
	if i >= 0 {
		if spent = r.files[i].spent; m.Retry {
			r.files[i].sent = r.now().Add(retryAfter - resendAfter)
		}
	}
	r.mu.Unlock()
	if i < 0 || m.Retry {
		return
	}
	// 先记下新的已用量再删文件：中间退出的话只会多算，不会少算。
	r.quotas.settle(m.Used, spent)
	r.mu.Lock()
	defer r.mu.Unlock()
	if i = at(); i >= 0 {
		r.remove(i)
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// writeAtomic 先写临时文件再改名，读到的永远是完整内容。文件只有网关自己能读。
func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
