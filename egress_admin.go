package main

// 出口与账号绑定的管理接口。面板只调这些，不直接碰文件。
import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func handleEgressList(w http.ResponseWriter, r *http.Request) {
	type view struct {
		Egress
		UsedBy []string `json:"used_by"`
	}
	list := egresses.List()
	out := make([]view, 0, len(list))
	for _, e := range list {
		out = append(out, view{Egress: e, UsedBy: egresses.UsedBy(e.ID)})
	}
	writeJSON(w, 200, map[string]any{"egresses": out})
}

func handleEgressUpsert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID       string `json:"id"`
		Label    string `json:"label"`
		Proxy    string `json:"proxy"`
		ExitIP   string `json:"exit_ip"`
		Region   string `json:"region"`
		Timezone string `json:"timezone"`
		Locale   string `json:"locale"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不合法: "+err.Error())
		return
	}
	e, err := egresses.Upsert(Egress{
		ID: in.ID, Label: in.Label, Proxy: in.Proxy, ExitIP: in.ExitIP,
		Region: in.Region, Timezone: in.Timezone, Locale: in.Locale, Enabled: true,
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, e)
}

func handleEgressPatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不合法: "+err.Error())
		return
	}
	if in.Enabled == nil {
		fail(w, 400, "只支持改 enabled")
		return
	}
	e, err := egresses.SetEnabled(r.PathValue("id"), *in.Enabled)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, e)
}

func handleEgressDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if used := egresses.UsedBy(id); len(used) > 0 {
		fail(w, 409, fmt.Sprintf("出口 %s 还绑着账号 %s，先解绑再删", id, strings.Join(used, ", ")))
		return
	}
	if err := egresses.Delete(id); err != nil {
		fail(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": id})
}

func handleEgressProbe(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	e, err := egresses.Probe(ctx, r.PathValue("id"))
	if err != nil {
		writeJSON(w, 200, map[string]any{"egress": e, "ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"egress": e, "ok": true})
}

// handleAccountBind 给账号绑定出口；auto=true 时从空闲出口里按账号名哈希挑一个，
// 保证同一批账号均匀落到不同 /24（前提是 egress.json 里的 ID 已按 /24 交错排列）。
func handleAccountBind(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EgressID string `json:"egress_id"`
		Auto     bool   `json:"auto"`
	}
	_ = readJSON(r, &in)
	id := strings.TrimSpace(in.EgressID)
	if in.Auto && id == "" {
		var err error
		if id, err = pickFreeEgress(r.PathValue("name")); err != nil {
			fail(w, 409, err.Error())
			return
		}
	}
	view, err := store.Bind(r.PathValue("name"), id)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, view)
}

func pickFreeEgress(name string) (string, error) {
	var free []string
	for _, e := range egresses.List() {
		if e.Enabled && len(egresses.UsedBy(e.ID)) == 0 {
			free = append(free, e.ID)
		}
	}
	if len(free) == 0 {
		return "", errors.New("没有空闲出口；先在 /api/egress 里加，或解绑不用的账号")
	}
	return free[fnv64(name)%uint64(len(free))], nil
}
