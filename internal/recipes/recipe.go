// SPDX-License-Identifier: Apache-2.0

// Package recipes 读引擎官方公布的模型配方，按官方的规则拼出启动命令。
//
// 配方只当作建议：这里不执行里面的任何内容，也不替调用方决定用不用。
// 设计见 docs/design/15-easy-deploy.md#6-官方配方和命令直接部署。
package recipes

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Recipe 是一份官方配方里平台用得到的部分。字段名和官方一致，所以解析后再存就是精简过的一份。
type Recipe struct {
	ID                string              `json:"hf_id"`
	Meta              Meta                `json:"meta"`
	Model             Model               `json:"model"`
	Features          Features            `json:"features,omitempty"`
	OptIn             []string            `json:"opt_in_features,omitempty"`
	HardwareOptIn     map[string][]string `json:"hardware_opt_in_features,omitempty"`
	Variants          map[string]Variant  `json:"variants,omitempty"`
	HardwareOverrides map[string]Override `json:"hardware_overrides,omitempty"`
	Dependencies      []Dependency        `json:"dependencies,omitempty"`
	Recommended       *Command            `json:"recommended_command,omitempty"`
}

// Meta 是配方的说明。
type Meta struct {
	Title    string            `json:"title,omitempty"`
	Updated  string            `json:"date_updated,omitempty"`
	Tasks    []string          `json:"tasks,omitempty"`
	Variant  string            `json:"variant,omitempty"` // 这一份是从别的配方里单独列出来的哪个版本
	Hardware map[string]string `json:"hardware,omitempty"`
}

// Model 是和模型有关的启动方式。
type Model struct {
	ID          string            `json:"model_id"`
	MinVersion  string            `json:"min_vllm_version,omitempty"`
	Nightly     bool              `json:"nightly_required,omitempty"`
	DockerImage Image             `json:"docker_image,omitzero"`
	Context     int               `json:"context_length,omitempty"`
	BaseArgs    []string          `json:"base_args,omitempty"`
	BaseEnv     map[string]string `json:"base_env,omitempty"`
}

// Variant 是同一个模型的另一种精度，通常在另一个仓库里。
type Variant struct {
	ModelID           string              `json:"model_id,omitempty"`
	Hub               string              `json:"hub,omitempty"`
	Label             string              `json:"label,omitempty"`
	Precision         string              `json:"precision,omitempty"`
	MemoryGB          float64             `json:"vram_minimum_gb,omitempty"`
	BaseArgs          []string            `json:"base_args,omitempty"` // 有就代替 Model.BaseArgs
	ExtraArgs         []string            `json:"extra_args,omitempty"`
	ExtraEnv          map[string]string   `json:"extra_env,omitempty"`
	RemoveEnv         []string            `json:"remove_env,omitempty"`
	DefaultModes      map[string]string   `json:"default_modes,omitempty"`
	SupportedFeatures *[]string           `json:"supported_features,omitempty"` // 没写是全部，空列表是一个都不行
	SupportedHardware []string            `json:"supported_hardware,omitempty"`
	MinVersion        string              `json:"min_vllm_version,omitempty"`
	Nightly           *bool               `json:"nightly_required,omitempty"`
	DockerImage       Image               `json:"docker_image,omitzero"`
	HardwareOverrides map[string]Override `json:"hardware_overrides,omitempty"`
}

// Override 是某种卡另外要加的内容。
type Override struct {
	ExtraArgs   []string          `json:"extra_args,omitempty"`
	ExtraEnv    map[string]string `json:"extra_env,omitempty"`
	RemoveEnv   []string          `json:"remove_env,omitempty"`
	DockerImage Image             `json:"docker_image,omitzero"`
}

// Feature 是一个可以开关的功能，例如工具调用、投机解码。
type Feature struct {
	Name        string            `json:"-"`
	Label       string            `json:"label,omitempty"`
	Description string            `json:"description,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Hardware    map[string]string `json:"hardware,omitempty"`
	Strategies  []string          `json:"strategies,omitempty"`
	Overrides   map[string]Swap   `json:"hardware_overrides,omitempty"`
	Modes       Modes             `json:"modes,omitempty"`
	DefaultMode string            `json:"default_mode,omitempty"`
	KVConnector json.RawMessage   `json:"kv_connector,omitempty"`
}

// Mode 是一个功能的几种做法之一。
type Mode struct {
	Name      string            `json:"-"`
	Label     string            `json:"label,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Variants  []string          `json:"variants,omitempty"`
	Hardware  map[string]string `json:"hardware,omitempty"`
	Overrides map[string]Swap   `json:"hardware_overrides,omitempty"`
}

// Swap 代替一个功能原来的参数和环境变量。
type Swap struct {
	Args *[]string          `json:"args,omitempty"`
	Env  *map[string]string `json:"env,omitempty"`
}

// Dependency 是官方说要另外安装的内容，只用来显示。
type Dependency struct {
	Command  string `json:"command"`
	Note     string `json:"note,omitempty"`
	Optional bool   `json:"optional,omitempty"`
}

// Command 是官方拼好的一条命令，用来核对平台拼得对不对。
type Command struct {
	Hardware string            `json:"hardware"`
	Strategy string            `json:"strategy"`
	Variant  string            `json:"variant"`
	Preset   string            `json:"preset,omitempty"`
	Nodes    int               `json:"node_count,omitempty"`
	Image    string            `json:"docker_image,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Argv     []string          `json:"argv,omitempty"`
	HeadArgv []string          `json:"head_argv,omitempty"` // 跨节点时 0 号机器的命令
	Spec     struct {
		ParallelFlag string            `json:"parallel_flag,omitempty"`
		Args         []string          `json:"vllm_args,omitempty"`
		Env          map[string]string `json:"env,omitempty"`
	} `json:"strategy_spec,omitzero"`
	Profile Profile `json:"hardware_profile,omitzero"`
}

// Words 是这条命令的全部内容；跨节点时是 0 号机器的。
func (c *Command) Words() []string {
	if len(c.Argv) > 0 {
		return c.Argv
	}
	return c.HeadArgv
}

// Profile 是官方登记的一种机器。
type Profile struct {
	Brand      string  `json:"brand,omitempty"`
	Generation string  `json:"generation,omitempty"`
	Arch       string  `json:"compute_arch,omitempty"`
	Name       string  `json:"display_name,omitempty"`
	GPUs       int     `json:"gpu_count,omitempty"`
	MemoryGB   float64 `json:"vram_gb,omitempty"`    // 全部卡加起来
	Restricted bool    `json:"restricted,omitempty"` // 编号只代表正好这么多张卡，例如 rtx_4090_2x
}

// Image 是镜像地址：官方有时写一个，有时按厂商分开写。
type Image struct {
	Any     string
	ByBrand map[string]string
}

// For 返回某个厂商的镜像；没有时返回空。只写了一个地址的，是给 NVIDIA 的。
func (m Image) For(brand string) string {
	if m.Any != "" && brand == "nvidia" {
		return m.Any
	}
	return m.ByBrand[brand]
}

// IsZero 供 omitzero 使用。
func (m Image) IsZero() bool { return m.Any == "" && len(m.ByBrand) == 0 }

// UnmarshalJSON 两种写法都认。
func (m *Image) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '{' {
		return json.Unmarshal(b, &m.ByBrand)
	}
	return json.Unmarshal(b, &m.Any)
}

// MarshalJSON 按原来的写法输出。
func (m Image) MarshalJSON() ([]byte, error) {
	if m.ByBrand != nil {
		return json.Marshal(m.ByBrand)
	}
	return json.Marshal(m.Any)
}

// Features 保留官方写的顺序：同一个参数出现两次时，后面的功能说了算。
type Features []Feature

// UnmarshalJSON 按顺序读一个对象。
func (fs *Features) UnmarshalJSON(b []byte) error {
	return ordered(b, func(k string, v json.RawMessage) error {
		f := Feature{}
		if err := json.Unmarshal(v, &f); err != nil {
			return fmt.Errorf("功能 %s：%w", k, err)
		}
		f.Name = k
		*fs = append(*fs, f)
		return nil
	})
}

// MarshalJSON 输出成对象。
func (fs Features) MarshalJSON() ([]byte, error) {
	return object(len(fs), func(i int) (string, any) { return fs[i].Name, fs[i] })
}

// Modes 同样保留顺序：没有写默认做法时，用第一个。
type Modes []Mode

// UnmarshalJSON 按顺序读一个对象。
func (ms *Modes) UnmarshalJSON(b []byte) error {
	return ordered(b, func(k string, v json.RawMessage) error {
		m := Mode{}
		if err := json.Unmarshal(v, &m); err != nil {
			return fmt.Errorf("做法 %s：%w", k, err)
		}
		m.Name = k
		*ms = append(*ms, m)
		return nil
	})
}

// MarshalJSON 输出成对象。
func (ms Modes) MarshalJSON() ([]byte, error) {
	return object(len(ms), func(i int) (string, any) { return ms[i].Name, ms[i] })
}

func ordered(b []byte, each func(string, json.RawMessage) error) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil {
		return err
	} else if t != json.Delim('{') {
		return errors.New("应为对象")
	}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return err
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return err
		}
		if err := each(k.(string), v); err != nil {
			return err
		}
	}
	return nil
}

func object(n int, at func(int) (string, any)) ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i := range n {
		k, v := at(i)
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		vb, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(kb)
		out.WriteByte(':')
		out.Write(vb)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// Parse 读一份配方。格式变了、内容不全时返回错误，调用方继续用上一次的。
func Parse(b []byte) (*Recipe, error) {
	var r Recipe
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	switch {
	case !strings.Contains(r.ID, "/"):
		return nil, errors.New("没有模型的仓库名")
	case r.Model.ID == "":
		return nil, errors.New("没有写启动时用的模型")
	case len(r.Variants) == 0:
		return nil, errors.New("没有写有哪些精度")
	}
	return &r, nil
}

// Repos 列出这份配方管哪些仓库，全部小写。
func (r *Recipe) Repos() []string {
	out := []string{strings.ToLower(r.ID), strings.ToLower(r.Model.ID)}
	for _, v := range r.Variants {
		if v.ModelID != "" {
			out = append(out, strings.ToLower(v.ModelID))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// VariantOf 找到某个仓库对应的版本；仓库就是这份配方的主仓库时是默认的那个。
func (r *Recipe) VariantOf(repo string) string {
	if d := r.Variants[defaultVariant]; strings.EqualFold(repo, r.Model.ID) && (d.ModelID == "" || strings.EqualFold(repo, d.ModelID)) {
		return defaultVariant
	}
	names := make([]string, 0, len(r.Variants))
	for k := range r.Variants {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		if strings.EqualFold(r.Variants[k].ModelID, repo) {
			return k
		}
	}
	return defaultVariant
}

const defaultVariant = "default"

// Sibling 是同一个模型的另一个仓库，通常是另一种精度。
type Sibling struct {
	Repo      string
	Variant   string
	Title     string
	Precision string
	MemoryGB  float64 // 官方写的最少显存，全部卡加起来
}

// Siblings 列出一份配方里的全部仓库。
func (r *Recipe) Siblings() []Sibling {
	var out []Sibling
	for _, k := range slices.Sorted(maps.Keys(r.Variants)) {
		v := r.Variants[k]
		s := Sibling{Repo: cmp.Or(v.ModelID, r.Model.ID), Variant: k, Title: v.Label, Precision: v.Precision, MemoryGB: v.MemoryGB}
		if !slices.ContainsFunc(out, func(o Sibling) bool { return strings.EqualFold(o.Repo, s.Repo) }) {
			out = append(out, s)
		}
	}
	return out
}
