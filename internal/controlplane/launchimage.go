// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
	"github.com/yaibest/yaihub/internal/store"
)

// 用哪个镜像、引擎版本够不够新，见 docs/design/15-easy-deploy.md#镜像和引擎版本。

const nightlyTag = "nightly" // 官方每天都在变的那个标签，也用来表示“还没有正式版本”

var releaseTag = regexp.MustCompile(`^v?(\d+(\.\d+)+)$`)

// needs 是配方要求的最低版本，和要不要用 nightly。
func needs(c *recipes.Composed) (version string, nightly bool) {
	if c.Version == nightlyTag {
		return "", true
	}
	return c.Version, c.Nightly
}

// officialRepo 判断是不是引擎官方的镜像仓库：和内置的引擎版本，或正在用的引擎版本同一个地址，包括域名。
func (l *launchPlan) officialRepo(repo string) bool {
	if own, _ := catalog.ImageRepo(l.ev.Image); own == repo {
		return true
	}
	return slices.Contains(builtinRepos()[l.ev.Engine], repo)
}

// builtinRepos 是内置的引擎版本用的镜像仓库，按引擎分。
var builtinRepos = sync.OnceValue(func() map[string][]string {
	out := map[string][]string{}
	all, _ := catalog.Builtin().Engines() // 启动时已经检查过
	for _, b := range all {
		repo, _ := catalog.ImageRepo(b.Spec.Image)
		out[b.Spec.Engine] = append(out[b.Spec.Engine], repo)
	}
	return out
})

// image 对照官方要求的镜像和登记的引擎版本。没有官方配方，命令里也没写镜像时返回空。
func (l *launchPlan) image(c *recipes.Composed) *api.LaunchImage {
	var version, image string
	var nightly, given bool
	if c != nil {
		version, nightly = needs(c)
		image = c.Image
	}
	switch {
	case l.pasted != nil && l.pasted.Image != "": // 用户自己写的，默认就用
		image, version, nightly, given = l.pasted.Image, "", false, true
	case c == nil:
		return nil
	}
	own := imageBase(l.ev.Image)
	if image == "" {
		image = own + ":latest"
	}
	repo, tag := catalog.ImageRepo(image)
	release := releaseTag.FindStringSubmatch(tag)
	if version == "" && release != nil {
		version = release[1]
	}
	out := &api.LaunchImage{Image: image, Need: version, Have: l.ev.Version}
	enough := version != "" && l.ev.Version != "" && !catalog.VersionLess(l.ev.Version, version)
	switch {
	case !l.officialRepo(repo):
		out.State, out.Used = api.ImageForeign, given
	case strings.HasPrefix(tag, nightlyTag) || nightly && (tag == "latest" || release != nil):
		if enough && !given { // 当时还没发布的内容，登记的版本里已经有了
			out.State = api.ImageOK
			break
		}
		if !strings.HasPrefix(tag, nightlyTag) {
			out.Image = own + ":" + nightlyTag
		}
		out.State, out.Used = api.ImageNightly, true
	case given || tag != "latest" && release == nil:
		out.State, out.Used = api.ImageSpecial, true
	case enough || version == "":
		out.State = api.ImageOK
	case l.ev.Version == "":
		out.State = api.ImageUnknown
	default:
		out.State = api.ImageOld
	}
	if l.useImage != nil && out.State != api.ImageOK {
		out.Used = *l.useImage
	}
	out.Text = l.imageText(out, given)
	return out
}

// imageBase 去掉标签和摘要，保留原来的写法。
func imageBase(s string) string {
	s, _, _ = strings.Cut(s, "@")
	if i := strings.LastIndexByte(s, ':'); i > strings.LastIndexByte(s, '/') {
		s = s[:i]
	}
	return s
}

func (l *launchPlan) imageText(m *api.LaunchImage, given bool) string {
	who := "官方写的镜像 "
	if given {
		who = "命令里写的镜像 "
	}
	rest := "，其余配置沿用引擎版本 " + l.ev.Name
	switch m.State {
	case api.ImageForeign:
		if m.Used {
			return who + m.Image + " 不是引擎官方的镜像仓库，请确认来源可靠" + rest
		}
		return who + m.Image + " 不是引擎官方的镜像仓库，没有用它"
	case api.ImageNightly:
		if m.Used {
			return "用 " + m.Image + rest + "。这个镜像每天都在变，部署后固定成当时的那一份"
		}
		return "官方要求用还没正式发布的版本（" + m.Image + "），现在用的是引擎版本 " + l.ev.Name + "，可能起不来"
	case api.ImageSpecial:
		switch {
		case m.Used && given:
			return "用命令里写的镜像 " + m.Image + rest
		case m.Used:
			return "用官方为这个模型单独发布的镜像 " + m.Image + rest
		}
		return who + m.Image + " 没有用，现在用的是引擎版本 " + l.ev.Name + "，可能起不来"
	case api.ImageUnknown:
		if !m.Used {
			return "官方要求 " + m.Need + "，引擎版本 " + l.ev.Name + " 没有写明版本号，不知道够不够新"
		}
	case api.ImageOld:
		if !m.Used {
			have := "登记的最新是 "
			if l.chosen {
				have = "现在选的是 "
			}
			return "官方要求 " + m.Need + "，" + have + m.Have + "，可能起不来"
		}
	case api.ImageOK:
		if m.Need != "" {
			return "官方要求 " + m.Need + "，登记的 " + m.Have + " 够新"
		}
		return ""
	}
	return "用官方的镜像 " + m.Image + rest
}

// newEnough 在同一个引擎登记的版本里，挑满足官方要求的最新一个；都不满足时返回版本号最大的。
func (s *Server) newEnough(ctx context.Context, now *engineVersion, r *recipes.Recipe, repo string) (*engineVersion, error) {
	need, _ := needs(r.Compose(recipes.Choice{Hardware: recipes.Hardware{Brand: now.Spec.Devices[0]}, Variant: r.VariantOf(repo)}))
	if need == "" || now.Spec.Version != "" && !catalog.VersionLess(now.Spec.Version, need) {
		return now, nil
	}
	all, err := store.Many[engineVersion](ctx, s.db, `SELECT * FROM engine_versions WHERE engine=$1 ORDER BY created_at DESC, name DESC`, now.Engine)
	if err != nil {
		return nil, err
	}
	best := now
	for i := range all {
		if v := all[i].Spec.Version; v != "" && (best.Spec.Version == "" && !catalog.VersionLess(v, need) || catalog.VersionLess(best.Spec.Version, v)) {
			best = &all[i]
		}
	}
	return best, nil
}

// fitsGB 按官方写的最少显存判断放不放得下。
func fitsGB(gb float64, cards []card) api.HubFit {
	most := func(n int) int64 { return int64(gb * 1e9 * wholeUse / float64(n)) } // 官方写的是整张卡，引擎能用九成
	if len(cards) == 0 || gb <= 0 {
		return api.HubFit{State: api.FitUnknown, Text: "不知道放不放得下"}
	}
	if maxFree(cards).free >= most(1) {
		return api.HubFit{State: api.FitCard, Text: "一张卡放得下"}
	}
	switch n, _ := wholeGroup(cards, 0, most); {
	case n == 1:
		return api.HubFit{State: api.FitCard, Text: "一张卡放得下"}
	case n > 1:
		return api.HubFit{State: api.FitCards, Text: "要 " + strconv.Itoa(n) + " 张空闲的卡"}
	}
	return api.HubFit{State: api.FitNone, Text: "放不下"}
}

// siblings 列出同一个模型的别的仓库：官方推荐的那一个；选的放不下时，还有放得下的。只提示，不替用户换。
func (l *launchPlan) siblings(all []*recipes.Recipe, cards []card, stuck bool) []api.LaunchSibling {
	var out []api.LaunchSibling
	if l.recipe == nil || len(cards) == 0 {
		return out
	}
	hw := recipes.HardwareOf(l.profiles, cardOf(maxFree(cards).Device), 1)
	advised := ""
	if rc := l.recipe.Recommended; rc != nil && slices.Contains(l.ev.Devices, strings.ToLower(rc.Profile.Brand)) {
		advised = official(rc.Words())
	}
	for _, r := range all {
		for _, s := range r.Siblings() {
			if strings.EqualFold(s.Repo, l.model) || slices.ContainsFunc(out, func(o api.LaunchSibling) bool { return strings.EqualFold(o.Id, s.Repo) }) {
				continue
			}
			o := api.LaunchSibling{Id: s.Repo, Title: s.Title, Precision: s.Precision, MemoryBytes: int64(s.MemoryGB * 1e9), Fit: fitsGB(s.MemoryGB, cards), Recommended: strings.EqualFold(s.Repo, advised)}
			fits := o.Fit.State == api.FitCard || o.Fit.State == api.FitCards
			if o.Recommended || stuck && fits && r.Listed(s.Variant, hw) {
				out = append(out, o)
			}
		}
	}
	// 放得下的在前，其中精度高的在前。
	slices.SortStableFunc(out, func(a, b api.LaunchSibling) int {
		rank := func(x api.LaunchSibling) int {
			if x.Fit.State == api.FitCard || x.Fit.State == api.FitCards {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(b.MemoryBytes, a.MemoryBytes))
	})
	return out
}
