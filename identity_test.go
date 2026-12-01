package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestIdentityIsDeterministicAndConsistent(t *testing.T) {
	eg := &Egress{ID: "e1", Region: "us-ca", Enabled: true}
	a := newIdentity("account-a", eg)
	b := newIdentity("account-a", eg)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("同名账号应得到同一套身份:\n%+v\n%+v", a, b)
	}
	if err := validateIdentity(a, eg); err != nil {
		t.Fatalf("身份自身不自洽: %v", err)
	}
	if a.Timezone != "America/Los_Angeles" || a.Locale != "en-US" {
		t.Fatalf("地理身份没跟出口走: %+v", a)
	}
	if !strings.Contains(a.UA, "Chrome/"+a.UAMajor+".") {
		t.Fatalf("UA 版本与 ua_major 不一致: %s / %s", a.UA, a.UAMajor)
	}
}

func TestIdentityRejectsGeoMismatch(t *testing.T) {
	eg := &Egress{ID: "e1", Region: "us-ca", Timezone: "America/Los_Angeles", Locale: "en-US"}
	id := newIdentity("account-a", eg)
	if err := validateIdentity(id, eg); err != nil {
		t.Fatal(err)
	}
	// 出口在美西、身份却在东京：比没有身份更容易被记住。
	id.Timezone = "Asia/Tokyo"
	if err := validateIdentity(id, eg); err == nil {
		t.Fatal("时区与出口不一致应当报错")
	}
}

func TestIdentityHeadersMatchBrowserShell(t *testing.T) {
	id := newIdentity("account-b", &Egress{ID: "e1", Region: "us-ca"})
	h := id.headers()
	if got, want := h["sec-ch-ua-platform"], `"`+id.Platform+`"`; got != want {
		t.Fatalf("sec-ch-ua-platform=%s，期望 %s", got, want)
	}
	if !strings.Contains(h["User-Agent"], "Chrome/"+id.UAMajor+".") {
		t.Fatalf("请求头 UA 与身份版本不一致: %s", h["User-Agent"])
	}
	if !strings.Contains(h["sec-ch-ua"], `Google Chrome";v="`+id.UAMajor+`"`) {
		t.Fatalf("client hints 版本与 UA 不一致: %s", h["sec-ch-ua"])
	}
	if h["Accept-Language"] != id.AcceptLanguage {
		t.Fatalf("语言头与身份不一致: %s vs %s", h["Accept-Language"], id.AcceptLanguage)
	}
}

func TestRecaptchaKeyIsolatesIdentityAndEgress(t *testing.T) {
	s := testEgressStore(t)
	for _, id := range []string{"e1", "e2"} {
		if _, err := s.Upsert(Egress{ID: id, Proxy: "http://127.0.0.1:2808" + id[len(id)-1:]}); err != nil {
			t.Fatal(err)
		}
	}
	idA := newIdentity("account-a", s.Get("e1"))
	idB := newIdentity("account-b", s.Get("e1"))
	credA := &WebCred{Account: &Account{Name: "a", EgressID: "e1", Identity: idA}}
	credB := &WebCred{Account: &Account{Name: "b", EgressID: "e1", Identity: idB}}
	credA2 := &WebCred{Account: &Account{Name: "a", EgressID: "e2", Identity: idA}}

	if recaptchaKeyFor(credA) == recaptchaKeyFor(credB) {
		t.Fatal("不同身份不应共用收割桶")
	}
	if recaptchaKeyFor(credA) == recaptchaKeyFor(credA2) {
		t.Fatal("同一身份换出口后不应复用旧桶（浏览器还挂在旧 IP 上）")
	}
	if recaptchaKeyFor(credA) != recaptchaKeyFor(&WebCred{Account: &Account{Name: "a", EgressID: "e1", Identity: idA}}) {
		t.Fatal("同身份同出口应命中同一个桶")
	}
	if recaptchaKeyFor(nil) != "default" || recaptchaKeyFor(&WebCred{Token: "x"}) != "default" {
		t.Fatal("未绑定身份应落在 default 桶")
	}
}
