package telemetry

import (
	"bytes"
	"strings"
	"testing"
)

func TestPrometheusIncludesBuildInfo(t *testing.T) {
	var buf bytes.Buffer
	New().Prometheus(&buf, "0.1.0", "deadbeef")
	if !strings.Contains(buf.String(), `cake_control_build_info{version="0.1.0",commit="deadbeef"} 1`) {
		t.Fatalf("got:\n%s", buf.String())
	}
}
