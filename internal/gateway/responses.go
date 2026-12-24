// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// Responses 接口的历史保存在引擎进程里，后续请求必须回到同一个副本。
// 网关把副本标识附在响应标识后面，后续请求带着它回来，这样换一个网关、网关重启都不影响，也不用共享状态。

const (
	pathResponses   = "/v1/responses"
	responseTag     = "_yh_"
	maxResponseBody = 32 << 20
)

// splitResponse 拆出引擎自己的响应标识和副本标识。没有标记时副本标识为空。
func splitResponse(id string) (engine, replica string) {
	if i := strings.LastIndex(id, responseTag); i > 0 {
		return id[:i], id[i+len(responseTag):]
	}
	return id, ""
}

func previousNotFound() *apiError {
	return &apiError{status: http.StatusNotFound, typ: "invalid_request_error", code: "previous_response_not_found",
		text: "找不到 previous_response_id 对应的历史。历史保存在当时处理请求的副本里，那个副本已经停止或重新启动。请去掉 previous_response_id，把完整的对话放进 input 重新发送"}
}

// tagger 给响应里的标识加上副本标识。
type tagger struct{ tag, sent, original string }

func (t *tagger) id(id string) string {
	switch id {
	case "":
		return id
	case t.sent:
		return t.original
	}
	return id + t.tag
}

// object 改写响应对象里的 id 和 previous_response_id，其他内容不动。
func (t *tagger) object(b []byte) []byte {
	ms, err := members(b)
	if err != nil {
		return b
	}
	var out []byte
	last := 0
	for _, m := range ms {
		var s string
		if (m.name != "id" && m.name != "previous_response_id") || json.Unmarshal(b[m.value.from:m.value.to], &s) != nil || s == "" {
			continue
		}
		q, _ := json.Marshal(t.id(s))
		out = append(append(out, b[last:m.value.from]...), q...)
		last = m.value.to
	}
	return append(out, b[last:]...)
}

var responseKey = []byte(`"response"`)

// event 改写流式事件里 response 字段的标识。
func (t *tagger) event(ev []byte) []byte {
	if !bytes.Contains(ev, responseKey) {
		return ev
	}
	var out []byte
	for line := range bytes.Lines(ev) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if ok {
			ms, err := members(data)
			for _, m := range ms {
				if err == nil && m.name == "response" && data[m.value.from] == '{' {
					line = append(append(append([]byte("data:"), data[:m.value.from]...), t.object(data[m.value.from:m.value.to])...), data[m.value.to:]...)
					break
				}
			}
		}
		out = append(out, line...)
	}
	return out
}
