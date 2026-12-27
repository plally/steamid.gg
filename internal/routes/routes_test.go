package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/plally/steamid.id/internal/db"
	"github.com/plally/steamid.id/internal/steamapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gabeID64 = "76561197960287930"

// fakeSteam emulates the two Steam Web API endpoints the app uses.
func fakeSteam(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case strings.Contains(r.URL.Path, "ResolveVanityURL"):
			switch q.Get("vanityurl") {
			case "gabelogannewell":
				w.Write([]byte(`{"response":{"steamid":"` + gabeID64 + `","success":1}}`))
			case "boom":
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.Write([]byte(`{"response":{"success":42,"message":"No match"}}`))
			}
		case strings.Contains(r.URL.Path, "GetPlayerSummaries"):
			var players []map[string]any
			for _, id := range strings.Split(q.Get("steamids"), ",") {
				players = append(players, map[string]any{
					"steamid":     id,
					"personaname": "Rabscuttle",
					"profileurl":  "https://steamcommunity.com/id/gabelogannewell/",
					"timecreated": 1063407589,
				})
			}
			json.NewEncoder(w).Encode(map[string]any{"response": map[string]any{"players": players}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestRouter(t *testing.T) http.Handler {
	t.Helper()
	mr := miniredis.RunT(t)
	t.Setenv("REDIS_URI", "redis://"+mr.Addr())
	store := db.NewRedis()
	t.Cleanup(func() { store.Close() })

	api := steamapi.New("test-key")
	api.BaseURL = fakeSteam(t).URL
	t.Cleanup(api.Close)

	return GetRouter(api, &store)
}

func get(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

var resolvableQueries = map[string]string{
	gabeID64:          "SteamID64",
	"STEAM_0:0:11101": "SteamID32",
	"[U:1:22202]":     "SteamID3",
	"https://steamcommunity.com/profiles/" + gabeID64: "Steam Profile URL",
	"https://steamcommunity.com/id/gabelogannewell/":  "Custom URL",
	"gabelogannewell":     "Custom URL Name",
	"  gabelogannewell  ": "Custom URL Name",
}

var unresolvableQueries = []struct {
	q         string
	code      int
	matchedAs string
}{
	{"", http.StatusBadRequest, ""},
	{"   ", http.StatusBadRequest, ""},
	{"STEAM_0:1:abc", http.StatusBadRequest, ""},
	{"nobodyhasthisname", http.StatusNotFound, "Custom URL Name"},
	{"boom", http.StatusBadGateway, "Custom URL Name"},
}

func TestResolveAPIRedirectsToUserAPI(t *testing.T) {
	h := newTestRouter(t)
	for q := range resolvableQueries {
		t.Run(q, func(t *testing.T) {
			rec := get(t, h, "/api/resolve?q="+url.QueryEscape(q))
			require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
			assert.Equal(t, "/api/user/"+gabeID64, rec.Header().Get("Location"))
			assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))

			// Following the redirect yields the player JSON.
			user := get(t, h, rec.Header().Get("Location"))
			require.Equal(t, http.StatusOK, user.Code)
			var body map[string]any
			require.NoError(t, json.Unmarshal(user.Body.Bytes(), &body))
			assert.Equal(t, gabeID64, body["SteamID64"])
			assert.Equal(t, "Rabscuttle", body["Username"])
		})
	}
}

func TestResolveAPIErrors(t *testing.T) {
	h := newTestRouter(t)
	for _, c := range unresolvableQueries {
		t.Run(c.q, func(t *testing.T) {
			rec := get(t, h, "/api/resolve?q="+url.QueryEscape(c.q))
			assert.Equal(t, c.code, rec.Code)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
			assert.NotEmpty(t, body["Error"])
			if c.matchedAs != "" {
				assert.Equal(t, c.matchedAs, body["MatchedAs"])
			} else {
				assert.NotContains(t, body, "MatchedAs")
			}
		})
	}
}

func TestResolveRedirectsToUserPage(t *testing.T) {
	h := newTestRouter(t)
	for q := range resolvableQueries {
		t.Run(q, func(t *testing.T) {
			rec := get(t, h, "/resolve?q="+url.QueryEscape(q))
			require.Equal(t, http.StatusFound, rec.Code)
			assert.Equal(t, "/user/"+gabeID64, rec.Header().Get("Location"))
		})
	}
}

func TestResolveErrorsRedirectToIndex(t *testing.T) {
	h := newTestRouter(t)
	for _, c := range unresolvableQueries {
		t.Run(c.q, func(t *testing.T) {
			rec := get(t, h, "/resolve?q="+url.QueryEscape(c.q))
			require.Equal(t, http.StatusFound, rec.Code)
			loc, err := url.Parse(rec.Header().Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, "/", loc.Path)
			assert.NotEmpty(t, loc.Query().Get("error"))
			if c.q != "" {
				assert.Equal(t, c.q, loc.Query().Get("q"), "query is kept so the search box is pre-filled")
			}

			// The index renders the error and pre-fills the search box.
			page := get(t, h, loc.String()).Body.String()
			assert.Contains(t, page, `class="error"`)
		})
	}
}

func TestLegacyPostSearchForwardsToResolve(t *testing.T) {
	h := newTestRouter(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader("search=STEAM_0%3A0%3A11101"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/resolve?q=STEAM_0%3A0%3A11101", rec.Header().Get("Location"))
}

func TestFrontendFormsUseResolve(t *testing.T) {
	h := newTestRouter(t)
	for _, page := range []string{"/", "/user/" + gabeID64} {
		t.Run(page, func(t *testing.T) {
			body := get(t, h, page).Body.String()
			assert.Contains(t, body, `<form action="/resolve" method="get">`)
			assert.Contains(t, body, `name="q"`)
			assert.NotContains(t, body, `action="/search"`)
		})
	}
}

func TestIndexPrefillsQuery(t *testing.T) {
	h := newTestRouter(t)
	for _, target := range []string{"/?q=foo_bar", "/?search=foo_bar", "/id/foo_bar"} {
		t.Run(target, func(t *testing.T) {
			rec := get(t, h, target)
			if rec.Code == http.StatusSeeOther {
				rec = get(t, h, rec.Header().Get("Location"))
			}
			assert.Contains(t, rec.Body.String(), `value="foo_bar"`)
		})
	}
}
