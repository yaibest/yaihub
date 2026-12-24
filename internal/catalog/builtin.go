// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"fmt"
	"io/fs"

	catalogdata "github.com/yaibest/yaihub/catalog"
	api "github.com/yaibest/yaihub/internal/apiv1"
)

// BuiltinVersion 是一份内置引擎版本及其原文。
type BuiltinVersion struct {
	Spec *api.EngineVersionSpec
	YAML string
}

// Builtin 加载内置引擎版本。
func Builtin() ([]BuiltinVersion, error) {
	files, err := fs.Glob(catalogdata.FS, "engines/*.yaml")
	if err != nil {
		return nil, err
	}
	var out []BuiltinVersion
	for _, f := range files {
		b, err := catalogdata.FS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		ev, err := ParseEngineVersion(b)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", f, err)
		}
		out = append(out, BuiltinVersion{ev, string(b)})
	}
	return out, nil
}

// BuiltinRules 加载内置诊断规则。
func BuiltinRules() ([]Rule, error) {
	files, err := fs.Glob(catalogdata.FS, "diagnosis/*.yaml")
	if err != nil {
		return nil, err
	}
	var out []Rule
	for _, f := range files {
		b, err := catalogdata.FS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		rs, err := ParseRules(b)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", f, err)
		}
		out = append(out, rs...)
	}
	return out, nil
}
