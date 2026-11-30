package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustParams(t *testing.T, model string, raw map[string]any) map[string]any {
	t.Helper()
	def, ok := mediaSchema[model]
	if !ok {
		t.Fatalf("schema 里没有 %s", model)
	}
	p, err := buildMediaParams(model, def.Variant, def.Mode, raw, 0)
	if err != nil {
		t.Fatalf("%s: %v", model, err)
	}
	return p
}

func TestBuildImageParamsPerFamily(t *testing.T) {
	cases := []struct {
		model string
		want  map[string]any
	}{
		{"nano-banana-2-lite", map[string]any{"aspect_ratio": "16:9", "image_size": "1K"}},
		{"nano-banana-2-1", map[string]any{"aspect_ratio": "16:9", "image_size": "1K", "output_format": "jpeg"}},
		{"gpt-image-2", map[string]any{"quality": "medium", "image_size": "1088x608"}},
		{"gpt-image-2.6-flare", map[string]any{"quality": "medium", "image_size": "1088x608", "reasoning_effort": "high"}},
		{"seedream-5-0", map[string]any{"watermark": false, "image_size": "2560x1440"}},
		{"minimax-h3-image", map[string]any{
			"image_size":    map[string]any{"width": 2720, "height": 1536},
			"output_format": "jpeg",
		}},
	}
	for _, c := range cases {
		got := mustParams(t, c.model, nil)
		if !equalJSON(got, c.want) {
			t.Errorf("%s params = %s, want %s", c.model, dump(got), dump(c.want))
		}
	}
}

func TestBuildVideoParamsPerFamily(t *testing.T) {
	cases := []struct {
		model string
		want  map[string]any
	}{
		{"minimax-h3", map[string]any{"duration": 5, "resolution": "768P", "aspect_ratio": "16:9"}},
		{"kling-3-pro", map[string]any{"duration": "5", "aspect_ratio": "16:9", "sound": "off"}},
		{"kling-o3-pro", map[string]any{"duration": 5, "aspect_ratio": "16:9", "generate_audio": false}},
		{"seedance-1-5-pro", map[string]any{"duration": 5, "ratio": "16:9", "resolution": "720p"}},
		{"wan-3-0", map[string]any{"duration": 5, "resolution": "720p", "aspect_ratio": "16:9", "generate_audio": true}},
	}
	for _, c := range cases {
		got := mustParams(t, c.model, nil)
		if !equalJSON(got, c.want) {
			t.Errorf("%s params = %s, want %s", c.model, dump(got), dump(c.want))
		}
	}
}

func TestAllSchemaModelsBuild(t *testing.T) {
	for model, def := range mediaSchema {
		p, err := buildMediaParams(model, def.Variant, def.Mode, nil, 0)
		if err != nil {
			t.Errorf("%s: %v", model, err)
			continue
		}
		if len(p) == 0 {
			t.Errorf("%s: 空 params", model)
		}
	}
}

func TestOpenAIStyleImageSizeTier(t *testing.T) {
	// OpenAI 入口传的是 image_size=1K 这种档位,seedream 只有 2K/4K → 吸附到 2K 的像素
	got := mustParams(t, "seedream-4-5", map[string]any{"aspect_ratio": "16:9", "image_size": "1K"})
	if !equalJSON(got, map[string]any{"watermark": false, "image_size": "2560x1440"}) {
		t.Fatalf("params = %s", dump(got))
	}
	// gpt-image 的 1K 也走像素表
	got = mustParams(t, "gpt-image-2.5-flare", map[string]any{"aspect_ratio": "1:1", "image_size": "1K"})
	if !equalJSON(got, map[string]any{"quality": "medium", "image_size": "1024x1024"}) {
		t.Fatalf("params = %s", dump(got))
	}
}

func TestExplicitPixelSize(t *testing.T) {
	got := mustParams(t, "gpt-image-2", map[string]any{"image_size": "1536x1024", "quality": "high"})
	if !equalJSON(got, map[string]any{"quality": "high", "image_size": "1536x1024"}) {
		t.Fatalf("params = %s", dump(got))
	}
	got = mustParams(t, "minimax-h3-image", map[string]any{"image_size": map[string]any{"width": 1280, "height": 720}})
	if !equalJSON(got, map[string]any{
		"image_size":    map[string]any{"width": 1280, "height": 720},
		"output_format": "jpeg",
	}) {
		t.Fatalf("params = %s", dump(got))
	}
}

func TestParamErrors(t *testing.T) {
	cases := []struct {
		model string
		raw   map[string]any
		want  string
	}{
		{"nano-banana", map[string]any{"resoluton": "1K"}, "不认识的参数"},
		{"nano-banana", map[string]any{"quality": "high"}, "不支持 quality"},
		{"gpt-image-2", map[string]any{"quality": "ultra"}, "不在该模型的档位"},
		{"minimax-h3", map[string]any{"duration": "4s"}, "不在该模型的档位"},
		{"minimax-h3", map[string]any{"resolution": "1080p"}, ""}, // 1080p 会吸附到最近的 768P,不报错
	}
	for _, c := range cases {
		def := mediaSchema[c.model]
		_, err := buildMediaParams(c.model, def.Variant, def.Mode, c.raw, 0)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s %v: 预期吸附成功,得到 %v", c.model, c.raw, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %v: err = %v, want 包含 %q", c.model, c.raw, err, c.want)
		}
	}
}

func TestUnknownModel(t *testing.T) {
	if _, err := buildMediaParams("nope", "t2i", "image", nil, 0); err == nil {
		t.Fatal("未知模型应当报错")
	}
}

func TestLegacyDurationSec(t *testing.T) {
	def := mediaSchema["minimax-h3"]
	p, err := buildMediaParams("minimax-h3", def.Variant, def.Mode, map[string]any{"resolution": "768P"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if p["duration"] != 10 {
		t.Fatalf("duration = %v, want 10", p["duration"])
	}
}

func equalJSON(a, b map[string]any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func dump(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
