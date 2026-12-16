package httpapi

import (
	"bytes"
	"encoding/json"
	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRetentionAndTrashAuthorization(t *testing.T) {
	h, _ := visibilityFixture(t)
	for _, tc := range []struct {
		method, path, role, body string
		want                     int
	}{
		{"GET", "/admin/retention", "", "", 401}, {"GET", "/admin/retention", "user", "", 403},
		{"GET", "/admin/retention", "admin", "", 200}, {"PUT", "/admin/retention", "admin", `{"trash_days":0,"version_days":0}`, 400},
		{"PUT", "/admin/retention", "admin", `{"trash_days":7,"version_days":90}`, 200},
		{"GET", "/trash", "admin", "", 403}, {"GET", "/trash", "user", "", 200},
		{"DELETE", "/trash/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "user", "", 400},
	} {
		r := httptest.NewRequest(tc.method, api.BasePath+tc.path, strings.NewReader(tc.body))
		if tc.role != "" {
			r.Header.Set("Authorization", "Bearer "+logTestToken(tc.role))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

// A client from before link support rejects unknown entry kinds, so without
// links=1 a stored symbolic link is described as the empty file that holds it.
func TestLinkEntriesAreOnlyReportedToClientsThatAsk(t *testing.T) {
	page := func() api.CatalogPage {
		return api.CatalogPage{Entries: []api.CatalogEntry{
			{ID: "11111111111111111111111111111111", Kind: api.Link, Mode: protocol.Standard, HeadVersionID: "22222222222222222222222222222222", HeadRevision: "1", Standard: &protocol.StandardMetadata{Name: "link", LinkTarget: "../target"}},
			{ID: "33333333333333333333333333333333", Kind: api.Directory, Mode: protocol.Standard, HeadRevision: "1", Standard: &protocol.StandardMetadata{Name: "folder"}},
		}}
	}
	older := page()
	pageWithoutLinks(httptest.NewRequest("GET", "/api/v1/catalog?limit=100", nil), &older)
	if link := older.Entries[0]; link.Kind != api.File || link.Standard.LinkTarget != "" || link.Validate(nil) != nil || older.Entries[1].Kind != api.Directory {
		t.Fatalf("older client view: %+v %+v", link, link.Standard)
	}
	body, _ := json.Marshal(older)
	if bytes.Contains(body, []byte("link_target")) || bytes.Contains(body, []byte(`"kind":"link"`)) {
		t.Fatalf("older client view mentions links: %s", body)
	}
	current := page()
	pageWithoutLinks(httptest.NewRequest("GET", "/api/v1/catalog?limit=100&links=1", nil), &current)
	if link := current.Entries[0]; link.Kind != api.Link || link.Standard.LinkTarget != "../target" || link.Validate(nil) != nil {
		t.Fatalf("current client view: %+v", link)
	}
}
