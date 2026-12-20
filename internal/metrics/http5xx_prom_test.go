package metrics

import (
	"strings"
	"testing"
)

// §EVAL01-20261220：quant_http_5xx_total 必须进入 Prometheus exposition（外置告警数据源）。
func TestPrometheusHTTP5xxExposed(t *testing.T) {
	before := strings.Contains(PrometheusExposition(), "quant_http_5xx_total ")
	if !before {
		t.Fatal("exposition missing quant_http_5xx_total")
	}
	HTTP5xx()
	s := PrometheusExposition()
	if !strings.Contains(s, "# TYPE quant_http_5xx_total counter") || !strings.Contains(s, "quant_http_5xx_total ") {
		t.Fatal("quant_http_5xx_total exposition malformed")
	}
}
