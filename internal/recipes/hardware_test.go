// SPDX-License-Identifier: Apache-2.0

package recipes

import (
	"testing"

	catalogdata "github.com/yaibest/yaihub/catalog"
)

func TestHardwareOf(t *testing.T) {
	b, err := ReadBundle(catalogdata.Upstream)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		model, compute string
		gib            float64
		n              int
		id, generation string
	}{
		{"NVIDIA GeForce RTX 4090", "8.9", 24, 1, "rtx_4090", "ada"},
		{"NVIDIA GeForce RTX 4090", "8.9", 24, 2, "rtx_4090_2x", "ada"},
		{"NVIDIA GeForce RTX 4090", "8.9", 24, 4, "", "ada"},
		{"NVIDIA GeForce RTX 4090 Laptop GPU", "8.9", 16, 1, "", "ada"},
		{"NVIDIA GeForce RTX 4090 D", "8.9", 24, 1, "", "ada"},
		{"NVIDIA GeForce RTX 3090", "8.6", 24, 2, "rtx_3090_2x", "ampere"},
		{"NVIDIA GeForce RTX 3090", "8.6", 24, 1, "", "ampere"},
		{"NVIDIA H100 80GB HBM3", "9.0", 79.6, 8, "h100", "hopper"},
		{"NVIDIA H100 80GB HBM3", "9.0", 79.6, 1, "h100", "hopper"},
		{"NVIDIA H200", "9.0", 140.4, 4, "h200", "hopper"},
		{"NVIDIA B300 SXM6 AC", "10.3", 268, 8, "", "blackwell"},
		{"NVIDIA RTX PRO 6000 Blackwell Server Edition", "12.0", 95.6, 1, "rtx_pro_6000", "blackwell"},
		{"NVIDIA A100-SXM4-80GB", "8.0", 80, 8, "", ""},
		{"Mystery", "", 24, 1, "", ""},
	} {
		got := HardwareOf(b.Hardware, Card{Vendor: "nvidia", Model: c.model, Compute: c.compute, Memory: int64(c.gib * (1 << 30))}, c.n)
		if got.ID != c.id || got.Generation != c.generation || got.Brand != "nvidia" {
			t.Errorf("%d 张 %s：%+v，应为 %q %q", c.n, c.model, got, c.id, c.generation)
		}
	}
}
