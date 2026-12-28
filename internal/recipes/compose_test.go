// SPDX-License-Identifier: Apache-2.0

package recipes

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	catalogdata "github.com/yaibest/yaihub/catalog"
	"github.com/yaibest/yaihub/internal/catalog"
)

// platform 是由平台决定的参数和环境变量，规则来自内置的 vLLM 引擎版本。
func platform(t *testing.T) func(string) bool {
	t.Helper()
	all, err := catalog.Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	for i := range all {
		if ev := all[i].Spec; ev.Engine == "vllm" {
			kind := catalog.FlagKinds(ev)
			return func(n string) bool {
				if !strings.HasPrefix(n, "-") {
					return slices.Contains(ev.Import.IgnoreEnv, n) || slices.Contains(ev.Import.ModelscopeEnv, n)
				}
				k := kind(n)
				return k == catalog.FlagManaged || k == catalog.FlagNodes || k == catalog.FlagLayout
			}
		}
	}
	t.Fatal("没有内置的 vLLM")
	return nil
}

// 用安装包里的全部官方配方核对：拼出来的和官方那条命令至少 95% 一致。
func TestComposeMatchesOfficial(t *testing.T) {
	b, err := ReadBundle(catalogdata.Upstream)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Recipes) < 500 || b.Hardware["h200"].Arch != "sm90" || b.License != "Apache-2.0" || b.Taken.IsZero() {
		t.Fatalf("快照不完整：%d 份，%+v", len(b.Recipes), b.Hardware["h200"])
	}
	skip := platform(t)
	same, all := 0, 0
	for _, e := range b.Recipes {
		r, err := Parse(e.Data)
		if err != nil {
			t.Errorf("%s：%v", e.ID, err)
			continue
		}
		if r.Recommended == nil || r.Recommended.Profile.Brand != "NVIDIA" {
			continue
		}
		all++
		if diff := r.Check(skip); len(diff) == 0 {
			same++
		} else {
			t.Logf("%s（%s）：%s", e.ID, r.Recommended.Hardware, strings.Join(diff, "，"))
		}
	}
	t.Logf("%d 条官方命令，%d 条一致", all, same)
	if all < 300 || same*100 < all*95 {
		t.Errorf("只有 %d/%d 一致，应至少 95%%", same, all)
	}
}

// 精简后再读一遍，内容不变。
func TestTrimKeepsMeaning(t *testing.T) {
	b, err := ReadBundle(catalogdata.Upstream)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range b.Recipes {
		one, err := trim(e.Data, "x")
		if err != nil {
			t.Fatal(e.ID, err)
		}
		if string(one.Data) != string(e.Data) {
			t.Fatalf("%s 再存一遍变了", e.ID)
		}
	}
}

const rules = `{
 "hf_id":"o/m","meta":{},
 "model":{"model_id":"o/m","min_vllm_version":"0.30.0","base_args":["--base","1","--same","model"],"base_env":{"A":"1","GONE":"1"},"docker_image":{"nvidia":"img:nv","amd":"img:amd"}},
 "variants":{
  "default":{"precision":"bf16"},
  "small":{"model_id":"o/m-fp8","precision":"fp8","extra_args":["--same=variant"],"min_vllm_version":"0.31.0","default_modes":{"spec":"two"},
    "hardware_overrides":{"arch:sm90":{"extra_args":["--by-arch"]},"hopper":{"extra_args":["--by-gen"]},"h200":{"extra_args":["--by-id"],"remove_env":["GONE"],"docker_image":"img:h200"}}},
  "alone":{"model_id":"o/m-alone","base_args":["--only"],"supported_features":[]}},
 "hardware_overrides":{"nvidia":{"extra_args":["--brand"]},"default":{"extra_args":["--fallback"]}},
 "opt_in_features":["spec","extra"],
 "features":{
  "tools":{"args":["--same","tools"],"env":{"A":"2"}},
  "extra":{"args":["--extra"]},
  "blocked":{"args":["--blocked"],"hardware":{"hopper":"unsupported"}},
  "multi":{"args":["--multi"],"strategies":["multi_node"]},
  "swap":{"args":["--swap","1"],"hardware_overrides":{"hopper":{"args":["--swap","2"]}}},
  "spec":{"default_mode":"one","modes":{"zero":{"args":["--spec","0"]},"one":{"args":["--spec","1"]},"two":{"args":["--spec","2"],"variants":["small"]}}}}
}`

func TestComposeRules(t *testing.T) {
	r, err := Parse([]byte(rules))
	if err != nil {
		t.Fatal(err)
	}
	h200 := Hardware{ID: "h200", Arch: "sm90", Generation: "hopper", Brand: "nvidia"}
	for _, c := range []struct {
		name   string
		choice Choice
		args   string
		env    string
		image  string
	}{
		{"模型和默认打开的功能", Choice{Hardware: Hardware{Brand: "nvidia"}, Strategy: "single"}, "--base 1 --brand --same tools --blocked --swap 1", "A=2 GONE=1", "img:nv"},
		{"不知道是什么卡", Choice{}, "--base 1 --fallback --same tools --blocked --multi --swap 1", "A=2 GONE=1", ""},
		{"同类卡只取最具体的，再加这一种卡的", Choice{Hardware: h200, Variant: "small", Strategy: "single"}, "--base 1 --brand --by-arch --by-id --same tools --swap 2 --spec 2", "A=2", "img:h200"},
		{"用户打开和关掉功能", Choice{Hardware: Hardware{Brand: "nvidia"}, Strategy: "single", Features: map[string]bool{"tools": false, "extra": true, "spec": true, "multi": true}}, "--base 1 --same model --brand --extra --blocked --swap 1 --spec 1", "A=1 GONE=1", "img:nv"},
		{"这个精度自己的一套，没有可选功能", Choice{Variant: "alone"}, "--only --fallback", "A=1 GONE=1", ""},
	} {
		got := r.Compose(c.choice)
		var args, env []string
		for _, a := range got.Args {
			args = append(append(args, a.Flag), a.Vals...)
		}
		for _, e := range got.Env {
			env = append(env, e.Name+"="+e.Value)
		}
		slices.Sort(env)
		if strings.Join(args, " ") != c.args || strings.Join(env, " ") != c.env || got.Image != c.image {
			t.Errorf("%s：\n  参数 %s\n  应为 %s\n  环境 %s 镜像 %s", c.name, strings.Join(args, " "), c.args, env, got.Image)
		}
	}
	if got := r.Compose(Choice{Variant: "small"}); got.Model != "o/m-fp8" || got.Version != "0.31.0" {
		t.Errorf("精度自己的仓库和版本要求没有生效：%+v", got)
	}
	if v := r.VariantOf("O/M-FP8"); v != "small" {
		t.Errorf("仓库名应不分大小写地对上：%s", v)
	}
	if got := r.Repos(); !reflect.DeepEqual(got, []string{"o/m", "o/m-alone", "o/m-fp8"}) {
		t.Errorf("仓库：%v", got)
	}
}

func TestCheckFindsDifferences(t *testing.T) {
	r, err := Parse([]byte(rules))
	if err != nil {
		t.Fatal(err)
	}
	cmd := `{"hardware":"h200","strategy":"single","variant":"default","argv":["vllm","serve","o/m","--base","1","--brand","--same","other","--new","--tp","8","--moe"],
	 "env":{"A":"2","GONE":"1","NET":"x"},"strategy_spec":{"parallel_flag":"--tp","vllm_args":["--moe"],"env":{"NET":"x"}},
	 "hardware_profile":{"brand":"NVIDIA","generation":"hopper","compute_arch":"sm90"}}`
	if err := json.Unmarshal([]byte(cmd), &r.Recommended); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(r.Check(func(n string) bool { return n == "--tp" }), "，")
	if want := "少了 --new，--same 的取值不同，多了 --swap"; got != want {
		t.Errorf("得到 %s，应为 %s", got, want)
	}
	r.Recommended = nil
	if len(r.Check(func(string) bool { return false })) == 0 {
		t.Error("没有官方命令时不能算一致")
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{``, `[]`, `{}`, `{"hf_id":"a/b"}`, `{"hf_id":"a/b","model":{"model_id":"a/b"}}`, `{"hf_id":"a/b","model":{"model_id":"a/b","base_args":{}},"variants":{"default":{}}}`,
		`{"hf_id":"a/b","model":{"model_id":"a/b"},"variants":{"default":{}},"features":[]}`} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("应拒绝 %s", s)
		}
	}
}
