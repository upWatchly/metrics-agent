package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/upwatchly/metrics-agent/internal/client"
)

func TestReportIgnoresLegacyLiveConfig(t *testing.T) {
	reports := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		reports <- body
		w.Write([]byte(`{"reportInterval":30,"liveMode":true,"liveInterval":1,"serverId":"s1","organizationId":"org"}`))
	}))
	defer srv.Close()

	a := &Agent{client: client.New(srv.URL, "test", false), latestMetrics: &client.MetricsReport{CPU: 42}}
	for i := 0; i < 2; i++ {
		a.send(context.Background())
		if interval := a.getReportInterval(); interval != 30*time.Second {
			t.Fatalf("report interval = %v", interval)
		}
		body := <-reports
		if body["cpu"] != float64(42) || (i == 1 && body["serverId"] != "s1") {
			t.Fatalf("unexpected report: %v", body)
		}
		for _, key := range []string{"processes", "dockerContainers", "liveMode"} {
			if _, present := body[key]; present {
				t.Errorf("unexpected field %s", key)
			}
		}
	}
}
