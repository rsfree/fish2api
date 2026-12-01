package main

// 出口与账号绑定的管理接口。面板只调这些，不直接碰文件。
import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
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

// autoBindOrQuarantine 导入账号后的默认动作：有出口池就绑一个空闲出口并生成身份；
// 池子里没有空闲出口时，账号照样保存，但自动隔离 —— 不隔离的话它会退回共享出口，
// 等于把新号直接塞进这次改造要切断的那条链路。
// 完全没配出口池（旧部署）时不自动隔离，保持原来的行为。
func autoBindOrQuarantine(name string) (egressID, warning string) {
	if os.Getenv("EGRESS_AUTO_BIND") == "0" {
		return "", ""
	}
	if len(egresses.List()) == 0 {
		return "", ""
	}
	if a := store.Get(name); a == nil || a.EgressID != "" {
		if a != nil {
			return a.EgressID, ""
		}
		return "", ""
	}
	id, err := autoBind(name)
	if err == nil {
		return id, ""
	}
	store.SetQuarantine(name, true)
	store.Save()
	return "", "没有可用出口（" + err.Error() + "）；账号已保存并自动隔离，加/解绑出口后再放回"
}

// autoBind 选一个空闲出口绑上。并发导入时两个请求可能挑到同一个，
// Bind 的唯一性检查会拒绝一个，这里换一个重试。
func autoBind(name string) (string, error) {
	var lastErr error
	for i := 0; i < 3; i++ {
		id, err := pickFreeEgress(name + "#" + strconv.Itoa(i))
		if err != nil {
			return "", err
		}
		if _, err := store.Bind(name, id); err != nil {
			lastErr = err
			continue
		}
		return id, nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有空闲出口")
	}
	return "", lastErr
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
