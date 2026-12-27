// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strconv"
)

const (
	pathGenerations = "/v1/images/generations"
	pathEdits       = "/v1/images/edits"
)

// readEdit 读编辑图片的表单，字段与 vLLM-Omni v0.34.0 相同。真引擎会下载 url 里的地址，假引擎不会。
func readEdit(r *http.Request, body []byte) (request, error) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		return request{}, err
	}
	f := r.MultipartForm
	if len(f.File["image"])+len(f.File["image[]"])+len(f.Value["url"])+len(f.Value["url[]"]) == 0 {
		return request{}, errors.New("Field 'image' or 'url' is required") //nolint:staticcheck // 真引擎的原文
	}
	n, _ := strconv.Atoi(r.FormValue("n"))
	return request{Model: r.FormValue("model"), N: n, Size: r.FormValue("size")}, nil
}

// drawImages 返回 n 张很小的图片，响应与 vLLM-Omni v0.34.0 相同：没有 usage。
func drawImages(w http.ResponseWriter, q *request, now int64) {
	n := cmp.Or(q.N, 1)
	if n < 1 || n > 10 {
		fail(w, http.StatusBadRequest, "Bad Request", "body.n", "Input should be less than or equal to 10")
		return
	}
	data := make([]object, n)
	for i := range data {
		m := image.NewRGBA(image.Rect(0, 0, 8, 8))
		for p := range 64 {
			m.Set(p%8, p/8, color.RGBA{uint8(p * 4), uint8(i * 25), 128, 255})
		}
		var b bytes.Buffer
		_ = png.Encode(&b, m)
		data[i] = object{"b64_json": base64.StdEncoding.EncodeToString(b.Bytes()), "url": nil, "revised_prompt": nil}
	}
	reply(w, http.StatusOK, object{"created": now, "data": data, "output_format": "png", "size": cmp.Or(q.Size, "1024x1024")})
}
