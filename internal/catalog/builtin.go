// SPDX-License-Identifier: Apache-2.0

package catalog

import api "github.com/yaibest/yaihub/internal/apiv1"

// EngineFile 是目录里的一份引擎版本及其原文。
type EngineFile struct {
	Spec *api.EngineVersionSpec
	YAML string
}

// Engines 读出目录里的引擎版本。
func (f Files) Engines() (out []EngineFile, err error) {
	err = f.Each(DirEngines, func(text string) error {
		ev, err := ParseEngineVersion([]byte(text))
		out = append(out, EngineFile{ev, text})
		return err
	})
	return out, err
}

// Rules 读出目录里的诊断规则。
func (f Files) Rules() (out []Rule, err error) {
	err = f.Each(DirDiagnosis, func(text string) error {
		rs, err := ParseRules([]byte(text))
		out = append(out, rs...)
		return err
	})
	return out, err
}
