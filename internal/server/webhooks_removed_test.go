package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// Webhooks and listener URLs are gone. Their old routes answer 404, even
// with their rows still in the database (the seed fills the kept tables),
// and the workspace list no longer reports a webhook count.
func TestWebhooksAreGone(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		dana := h.as("u_dana") // an Owner of Acme, so no route is hidden from her by role
		for _, r := range []struct{ method, path string }{
			{http.MethodGet, relBase + "/webhooks"},
			{http.MethodPost, relBase + "/webhooks"},
			{http.MethodPatch, relBase + "/webhooks/wh_05"},
			{http.MethodDelete, relBase + "/webhooks/wh_05"},
			{http.MethodPost, relBase + "/webhooks/wh_05/secret/rotate"},
			{http.MethodPost, relBase + "/webhook-dead-letters/dl_1/redeliver"},
			{http.MethodPost, relBase + "/listeners"},
			{http.MethodPatch, relBase + "/listeners/lsn_8Kq2vT"},
			{http.MethodDelete, relBase + "/listeners/lsn_8Kq2vT"},
			{http.MethodPost, relBase + "/listeners/lsn_8Kq2vT/secret/rotate"},
		} {
			res := h.do(dana, r.method, r.path, map[string]any{"name": "x", "url": "https://example.com/hook"}, nil)
			res.Body.Close()
			if res.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", r.method, r.path, res.StatusCode)
			}
		}

		// A third party still configured with a listener URL: no session,
		// any method. The reply is the API's JSON 404, not the web app.
		for _, m := range []string{http.MethodPost, http.MethodGet} {
			res := h.do(h.client(), m, "/hooks/v1/lsn_8Kq2vT", map[string]string{"body": "build failed"}, nil)
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			var e struct {
				Error string `json:"error"`
			}
			if res.StatusCode != http.StatusNotFound || json.Unmarshal(raw, &e) != nil || e.Error != "not_found" {
				t.Errorf("%s /hooks/v1/… = %d %s, want a JSON 404 not_found", m, res.StatusCode, raw)
			}
		}

		res := h.get(dana, "/api/v1/orgs/org_acme/workspaces", http.StatusOK)
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if strings.Contains(string(raw), `"webhooks"`) {
			t.Errorf("the workspace list still reports webhooks: %s", raw)
		}
	})
}
