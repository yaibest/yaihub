// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"

	catalogdata "github.com/yaibest/yaihub/catalog"
	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/yamlx"
)

// Recipe 是一条模型配方，和编译好的仓库名规则。
type Recipe struct {
	api.Recipe
	res []*regexp.Regexp
}

// Recipes 加载内置的模型配方。
func Recipes() ([]Recipe, error) {
	files, err := fs.Glob(catalogdata.FS, "recipes/*.yaml")
	if err != nil {
		return nil, err
	}
	var out []Recipe
	for _, f := range files {
		b, err := catalogdata.FS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var in struct {
			Kind    string       `json:"kind"`
			Source  string       `json:"source"`
			Recipes []api.Recipe `json:"recipes"`
		}
		if _, err := yamlx.Decode(b, &in); err != nil {
			return nil, fmt.Errorf("%s：%w", f, err)
		}
		for _, r := range in.Recipes {
			x := Recipe{Recipe: r}
			x.Source = in.Source
			if r.Name == "" || len(r.Engines) == 0 || len(r.Architectures)+len(r.Repositories) == 0 {
				return nil, fmt.Errorf("%s：配方 %q 缺少名字、引擎或匹配条件", f, r.Name)
			}
			for _, p := range r.Repositories {
				re, err := regexp.Compile("(?i)" + p)
				if err != nil {
					return nil, fmt.Errorf("%s：配方 %s：%w", f, r.Name, err)
				}
				x.res = append(x.res, re)
			}
			out = append(out, x)
		}
	}
	return out, nil
}

// MatchRecipe 按仓库名、再按模型架构找配方；找不到返回空。
func MatchRecipe(all []Recipe, repo, arch string) *api.Recipe {
	for i := range all {
		if slices.ContainsFunc(all[i].res, func(re *regexp.Regexp) bool { return re.MatchString(repo) }) {
			return &all[i].Recipe
		}
	}
	for i := range all {
		if arch != "" && slices.Contains(all[i].Architectures, arch) {
			return &all[i].Recipe
		}
	}
	return nil
}
