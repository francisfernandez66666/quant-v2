package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// §S06-20261220：可信代理/XFF 解析纪律表驱动测试（默认 CIDR 下伪造 XFF 不可生效）。
func TestTrustedProxyXFFDiscipline(t *testing.T) {
	orig := trustedProxyCIDRs
	defer func() { trustedProxyCIDRs = orig }()
	trustedProxyCIDRs = parseTrustedProxyCIDRs([]string{
		"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
	})
	cases := []struct {
		name string
		peer string
		xff  string
		want string
	}{
		{"public peer ignores forged xff", "8.8.8.8:1234", "1.2.3.4", "8.8.8.8"},
		{"loopback caddy takes untrusted xff", "127.0.0.1:9999", "1.2.3.4", "1.2.3.4"},
		{"multi-level trusted hops skipped right-to-left", "127.0.0.1:9999", "1.2.3.4, 10.0.0.2", "1.2.3.4"},
		{"all trusted falls back to peer", "127.0.0.1:9999", "10.0.0.2, 127.0.0.5", "127.0.0.1"},
		{"empty xff falls back to peer", "10.0.0.1:2222", "", "10.0.0.1"},
		{"garbage xff entry skipped", "127.0.0.1:1", "not-an-ip, 9.9.9.9", "9.9.9.9"},
		{"ipv6 loopback trusted", "[::1]:1234", "5.6.7.8", "5.6.7.8"},
		{"invalid remote addr uses raw host", "bogus", "1.2.3.4", "bogus"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
			r.RemoteAddr = tc.peer
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if got := clientIP(r); got != tc.want {
				t.Fatalf("clientIP(%s, xff=%q)=%q want %q", tc.peer, tc.xff, got, tc.want)
			}
		})
	}
}

// 全通配网段必须被识别（配置告警）且不污染默认可信列表。
func TestTrustedProxyWildcardWarning(t *testing.T) {
	got := parseTrustedProxyCIDRs([]string{"0.0.0.0/0", "::/0", "bad-cidr", "127.0.0.1/32"})
	if len(got) != 3 {
		t.Fatalf("expected 3 valid cidrs, got %d", len(got))
	}
	wild := 0
	for _, n := range got {
		if ones, bits := n.Mask.Size(); bits > 0 && ones == 0 {
			wild++
		}
	}
	if wild != 2 {
		t.Fatalf("wildcard cidrs=%d want 2", wild)
	}
	for _, n := range trustedProxyCIDRs {
		if ones, bits := n.Mask.Size(); bits > 0 && ones == 0 {
			t.Fatalf("default trustedProxyCIDRs must not include wildcard %s", n.String())
		}
	}
	if isTrustedProxy("8.8.8.8") {
		t.Fatal("default trustedProxyCIDRs must not trust public IP")
	}
	if !isTrustedProxy("127.0.0.1") {
		t.Fatal("default trustedProxyCIDRs must trust loopback")
	}
}
