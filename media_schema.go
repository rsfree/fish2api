// 图像/视频模型的参数档位表(从 fish.audio 网页前端提取,2026-12-01 更新到 32 个模型)。
// 每个模型:mode(image/video)、默认 variant(t2i/t2v)、参数族(family)、
// UI 档位(aspect_ratio / resolution / quality / reasoning / duration)、默认值与数量上限。
//
// 这里是「面板能选什么」的清单;上游真实的 params 键名和像素串由 media_params.go
// 按 family 折算(不同模型族并不统一:image_size 可能是档位串、像素串或 {width,height})。
package main

import (
	_ "embed"
	"encoding/json"
)

//go:embed media-schema.json
var mediaSchemaJSON []byte

// mediaSchema 模型名 → 参数定义。
var mediaSchema = func() map[string]mediaModelSchema {
	var m map[string]mediaModelSchema
	_ = json.Unmarshal(mediaSchemaJSON, &m)
	return m
}()

type mediaModelSchema struct {
	Mode     string              `json:"mode"`
	Variant  string              `json:"variant"`
	Family   string              `json:"family"`    // 参数族,决定 params 的键名与像素换算
	MaxCount int                 `json:"max_count"` // 上游单次最多几张
	Params   map[string][]string `json:"params"`
	Defaults map[string]any      `json:"defaults"`
}
