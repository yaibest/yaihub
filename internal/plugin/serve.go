// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
)

// Plugin 由 Go 写的插件实现。
type Plugin interface {
	Inventory() (*Inventory, error)
	Health() (*Health, error)
	Metrics() (*Metrics, error)
	Allocate(AllocateParams) (*Allocation, error)
}

const maxLine = 4 << 20

// Serve 处理请求直到输入关闭。请求按顺序处理，超时由节点代理负责。
func Serve(p Plugin, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		var req Request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			return fmt.Errorf("请求不是合法的 JSON：%w", err)
		}
		resp := Response{ID: req.ID}
		if v, err := dispatch(p, &req); err != nil {
			resp.Error = err.Error()
		} else if resp.Result, err = json.Marshal(v); err != nil {
			resp.Error = err.Error()
		}
		if err := enc.Encode(&resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func dispatch(p Plugin, req *Request) (any, error) {
	if req.Version != Version {
		return nil, fmt.Errorf("插件支持接口版本 %d，请求的是 %d", Version, req.Version)
	}
	switch req.Method {
	case MethodInventory:
		return p.Inventory()
	case MethodHealth:
		return p.Health()
	case MethodMetrics:
		return p.Metrics()
	case MethodAllocate:
		var a AllocateParams
		if err := json.Unmarshal(req.Params, &a); err != nil {
			return nil, err
		}
		return p.Allocate(a)
	}
	return nil, fmt.Errorf("未知的调用 %q", req.Method)
}
