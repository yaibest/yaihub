// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"slices"
	"testing"
)

func TestRecipes(t *testing.T) {
	all, err := Builtin().Recipes()
	if err != nil {
		t.Fatal(err)
	}
	engines, err := Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, r := range all {
		if names[r.Name] {
			t.Errorf("配方 %s 重复", r.Name)
		}
		names[r.Name] = true
		for _, e := range r.Engines {
			if !slices.ContainsFunc(engines, func(b EngineFile) bool { return b.Spec.Engine == e.Engine }) {
				t.Errorf("配方 %s 用了没有的引擎 %s", r.Name, e.Engine)
			}
		}
	}
	for _, c := range []struct{ repo, arch, want string }{
		{"Qwen/Qwen3-8B", "Qwen3ForCausalLM", "qwen3"},
		{"Qwen/Qwen3-30B-A3B", "", "qwen3"},
		{"Qwen/Qwen3-Coder-30B-A3B-Instruct", "Qwen3MoeForCausalLM", "qwen3-coder"},
		{"Qwen/Qwen3-Embedding-8B", "", ""},
		{"someone/my-finetune", "Qwen3ForCausalLM", "qwen3"},
		{"deepseek-ai/DeepSeek-R1-Distill-Qwen-7B", "Qwen2ForCausalLM", "deepseek-r1"},
		{"deepseek-ai/DeepSeek-V3.1", "DeepseekV3ForCausalLM", "deepseek-v3.1"},
		{"deepseek-ai/DeepSeek-V3-0324", "DeepseekV3ForCausalLM", "deepseek-v3"},
		{"moonshotai/Kimi-K2-Thinking", "", "kimi-k2-thinking"},
		{"openai/gpt-oss-20b", "", "gpt-oss"},
		{"openai/whisper-large-v3", "WhisperForConditionalGeneration", ""},
		{"/data/models/demo", "LlamaForCausalLM", ""},
	} {
		got := ""
		if r := MatchRecipe(all, c.repo, c.arch); r != nil {
			got = r.Name
		}
		if got != c.want {
			t.Errorf("%s（%s）：得到 %q，期望 %q", c.repo, c.arch, got, c.want)
		}
	}
}
