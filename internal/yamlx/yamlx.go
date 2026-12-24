// SPDX-License-Identifier: Apache-2.0

// Package yamlx 把 YAML 严格解码到带 json 标签的结构体，错误信息指明行号和字段。
package yamlx

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// Doc 是多文档 YAML 中的一份。
type Doc struct {
	Node *yaml.Node
	Text string
}

// Split 解析多文档 YAML，跳过空文档。
func Split(data []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []*yaml.Node
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("YAML 格式错误：%w", err)
		}
		root := &n
		if root.Kind == yaml.DocumentNode {
			if len(root.Content) == 0 {
				continue
			}
			root = root.Content[0]
		}
		if root.Tag == "!!null" {
			continue
		}
		out = append(out, root)
	}
}

// Decode 解析单份文档。
func Decode(data []byte, v any) (*yaml.Node, error) {
	docs, err := Split(data)
	if err != nil {
		return nil, err
	}
	if len(docs) != 1 {
		return nil, fmt.Errorf("应当只有一份 YAML 文档，实际有 %d 份", len(docs))
	}
	return docs[0], DecodeNode(docs[0], v)
}

// DecodeNode 把节点解码到 v；skip 列出由调用方处理的顶层字段。
func DecodeNode(n *yaml.Node, v any, skip ...string) error {
	return decode(n, reflect.ValueOf(v).Elem(), "", skip)
}

func at(n *yaml.Node, path, format string, a ...any) error {
	if path == "" {
		path = "文档"
	}
	return fmt.Errorf("第 %d 行，%s：%s", n.Line, path, fmt.Sprintf(format, a...))
}

func join(p, k string) string {
	if p == "" {
		return k
	}
	return p + "." + k
}

var timeType = reflect.TypeOf(time.Time{})

func decode(n *yaml.Node, v reflect.Value, path string, skip []string) error {
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if v.Kind() == reflect.Pointer {
		if n.Tag == "!!null" {
			return nil
		}
		v.Set(reflect.New(v.Type().Elem()))
		return decode(n, v.Elem(), path, skip)
	}
	if n.Tag == "!!null" {
		return nil
	}
	if v.Type() == timeType {
		t, err := time.Parse(time.RFC3339, n.Value)
		if err != nil {
			return at(n, path, "应为 RFC 3339 时间，例如 2027-01-01T00:00:00Z")
		}
		v.Set(reflect.ValueOf(t))
		return nil
	}
	switch v.Kind() {
	case reflect.Struct:
		if n.Kind != yaml.MappingNode {
			return at(n, path, "应为键值对")
		}
		fields := map[string]int{}
		for i := 0; i < v.NumField(); i++ {
			name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
			if name != "" && name != "-" {
				fields[name] = i
			}
		}
		seen := map[string]bool{}
	next:
		for i := 0; i < len(n.Content); i += 2 {
			k, val := n.Content[i], n.Content[i+1]
			if seen[k.Value] {
				return at(k, join(path, k.Value), "字段重复")
			}
			seen[k.Value] = true
			for _, s := range skip {
				if s == k.Value {
					continue next
				}
			}
			idx, ok := fields[k.Value]
			if !ok {
				return at(k, join(path, k.Value), "未知字段")
			}
			if err := decode(val, v.Field(idx), join(path, k.Value), nil); err != nil {
				return err
			}
		}
	case reflect.Map:
		if n.Kind != yaml.MappingNode {
			return at(n, path, "应为键值对")
		}
		m := reflect.MakeMapWithSize(v.Type(), len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			el := reflect.New(v.Type().Elem()).Elem()
			if err := decode(n.Content[i+1], el, join(path, n.Content[i].Value), nil); err != nil {
				return err
			}
			key := reflect.New(v.Type().Key()).Elem()
			key.SetString(n.Content[i].Value)
			m.SetMapIndex(key, el)
		}
		v.Set(m)
	case reflect.Slice:
		if n.Kind != yaml.SequenceNode {
			return at(n, path, "应为列表")
		}
		s := reflect.MakeSlice(v.Type(), len(n.Content), len(n.Content))
		for i, c := range n.Content {
			if err := decode(c, s.Index(i), fmt.Sprintf("%s[%d]", path, i), nil); err != nil {
				return err
			}
		}
		v.Set(s)
	default:
		if n.Kind != yaml.ScalarNode {
			return at(n, path, "应为单个值")
		}
		switch v.Kind() {
		case reflect.String:
			v.SetString(n.Value)
		case reflect.Bool:
			b, err := strconv.ParseBool(n.Value)
			if err != nil {
				return at(n, path, "应为 true 或 false")
			}
			v.SetBool(b)
		case reflect.Int, reflect.Int32, reflect.Int64:
			x, err := strconv.ParseInt(n.Value, 10, 64)
			if err != nil {
				return at(n, path, "应为整数")
			}
			v.SetInt(x)
		case reflect.Float64, reflect.Float32:
			x, err := strconv.ParseFloat(n.Value, 64)
			if err != nil {
				return at(n, path, "应为数字")
			}
			v.SetFloat(x)
		default:
			return at(n, path, "不支持的字段类型 %s", v.Type())
		}
	}
	return nil
}

// Find 返回顶层字段的值节点。
func Find(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// Scalars 遍历所有标量节点。
func Scalars(n *yaml.Node, path string, fn func(n *yaml.Node, path string) error) error {
	switch n.Kind {
	case yaml.ScalarNode:
		return fn(n, path)
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			if err := Scalars(n.Content[i+1], join(path, n.Content[i].Value), fn); err != nil {
				return err
			}
		}
	default:
		for i, c := range n.Content {
			if err := Scalars(c, fmt.Sprintf("%s[%d]", path, i), fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// Errorf 生成带行号的错误。
func Errorf(n *yaml.Node, path, format string, a ...any) error { return at(n, path, format, a...) }
