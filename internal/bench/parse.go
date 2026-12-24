// SPDX-License-Identifier: Apache-2.0

package bench

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// 工具输出的格式，由 catalog/benchmarks 里的 format 选择。字段对照过的源码版本写在各自的数据文件里。
const (
	FormatGuideLLM = "guidellm"
	FormatVLLM     = "vllm-bench"
	FormatOmni     = "vllm-omni-tts"
)

// Parse 从工具的结果文件里取出逐请求的计时。audio 是各请求的输入音频时长，按发出的顺序循环使用。
func Parse(format string, data []byte, audio []float64) (*Result, error) {
	var res *Result
	var err error
	switch format {
	case FormatGuideLLM:
		res, err = parseGuideLLM(data)
	case FormatVLLM, FormatOmni:
		res, err = parseVLLM(data, audio)
	default:
		return nil, fmt.Errorf("不支持的压测结果格式 %q", format)
	}
	if err != nil {
		return nil, fmt.Errorf("解析压测结果失败：%w", err)
	}
	if len(res.Records) == 0 {
		return nil, errors.New("压测工具没有给出任何请求的结果")
	}
	for i := range res.Records {
		if e := []rune(strings.TrimSpace(res.Records[i].Error)); len(e) > 300 {
			res.Records[i].Error = string(e[:300]) + "…"
		}
	}
	return res, nil
}

type guideRequest struct {
	Start  float64 `json:"request_start_time"`
	End    float64 `json:"request_end_time"`
	TTFT   float64 `json:"time_to_first_token_ms"`
	Input  int     `json:"prompt_tokens"`
	Output int     `json:"output_tokens"`
	Info   struct {
		Error   *string `json:"error"`
		Timings struct {
			Start float64 `json:"request_start"`
			First float64 `json:"first_token_iteration"`
			End   float64 `json:"resolve_end"`
		} `json:"timings"`
	} `json:"info"`
}

func parseGuideLLM(data []byte) (*Result, error) {
	var in struct {
		Benchmarks []struct {
			Duration float64 `json:"duration"`
			Requests struct {
				Successful []guideRequest `json:"successful"`
				Errored    []guideRequest `json:"errored"`
				Incomplete []guideRequest `json:"incomplete"`
			} `json:"requests"`
		} `json:"benchmarks"`
	}
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	if len(in.Benchmarks) != 1 {
		return nil, fmt.Errorf("应当只有一档结果，实际有 %d 档", len(in.Benchmarks))
	}
	b := in.Benchmarks[0]
	res := &Result{Seconds: b.Duration}
	for _, r := range b.Requests.Successful {
		res.Records = append(res.Records, Record{Start: r.Start, TTFT: r.TTFT / 1000, Latency: r.End - r.Start, In: r.Input, Out: r.Output})
	}
	for _, r := range b.Requests.Errored {
		msg := "请求失败"
		if r.Info.Error != nil && *r.Info.Error != "" {
			msg = *r.Info.Error
		}
		res.Records = append(res.Records, Record{Start: r.Info.Timings.Start, Error: msg})
	}
	for _, r := range b.Requests.Incomplete {
		t := r.Info.Timings
		if t.Start == 0 { // 还没有发出去
			continue
		}
		x := Record{Start: t.Start, Cut: true, Latency: max(0, t.End-t.Start)}
		if t.First > 0 {
			x.TTFT = t.First - t.Start
		}
		res.Records = append(res.Records, x)
	}
	return res, nil
}

// at 取第 i 个值，兼容 Python 写出的 null。
func at[T any](v []*T, i int) (out T) {
	if i < len(v) && v[i] != nil {
		return *v[i]
	}
	return out
}

func parseVLLM(data []byte, audio []float64) (*Result, error) {
	var in struct {
		Duration float64    `json:"duration"`
		Input    []*int     `json:"input_lens"`
		Output   []*int     `json:"output_lens"`
		TTFT     []*float64 `json:"ttfts"`
		Latency  []*float64 `json:"latencies"`
		Start    []*float64 `json:"start_times"`
		Errors   []*string  `json:"errors"`
		Audio    []*struct {
			Duration float64 `json:"audio_duration_s"`
			Latency  float64 `json:"audio_latency_s"`
		} `json:"request_audio_metrics"`
		Stream []*struct {
			Arrivals []float64 `json:"chunk_arrival_times_s"`
		} `json:"audio_stream_details"`
	}
	if err := json.Unmarshal(sanitize(data), &in); err != nil {
		return nil, err
	}
	res := &Result{Seconds: in.Duration}
	for i := range max(len(in.Latency), len(in.Errors), len(in.TTFT)) {
		r := Record{Start: at(in.Start, i), TTFT: at(in.TTFT, i), Latency: at(in.Latency, i), In: at(in.Input, i), Out: at(in.Output, i), Error: at(in.Errors, i)}
		if len(audio) > 0 {
			r.Audio = audio[i%len(audio)]
		}
		if a := at(in.Audio, i); a.Duration > 0 {
			r.Audio, r.Latency = a.Duration, a.Latency
		}
		if s := at(in.Stream, i); len(s.Arrivals) > 0 {
			r.TTFT = s.Arrivals[0]
		}
		if r.Error == "" && r.Latency <= 0 {
			r.Error = "没有返回结果"
		}
		res.Records = append(res.Records, r)
	}
	return res, nil
}

// sanitize 把 Python 写出的 NaN 和 Infinity 换成 null，它们不是合法的 JSON。
func sanitize(b []byte) []byte {
	out := make([]byte, 0, len(b))
	str := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if str {
			out = append(out, c)
			if c == '\\' && i+1 < len(b) {
				i++
				out = append(out, b[i])
			} else if c == '"' {
				str = false
			}
			continue
		}
		skip := 0
		if c != '-' && c != 'I' && c != 'N' {
			str = c == '"'
			out = append(out, c)
			continue
		}
		for _, w := range []string{"-Infinity", "Infinity", "NaN"} {
			if strings.HasPrefix(string(b[i:min(len(b), i+len(w))]), w) {
				skip = len(w)
				break
			}
		}
		if skip > 0 {
			out = append(out, "null"...)
			i += skip - 1
			continue
		}
		out = append(out, c)
	}
	return out
}

// Count 估算要发多少个请求才能压满 seconds 秒，用于只能指定请求数的工具。
func Count(rate, seconds, concurrency float64) int {
	n := math.Ceil(rate * seconds)
	return int(math.Min(20000, math.Max(n, math.Max(4, 2*concurrency))))
}
