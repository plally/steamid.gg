package routes

import (
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/plally/steamid.id/internal/db"
	"github.com/plally/steamid.id/internal/steamapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gabeID64 = "76561197960287930"

// fakeSteam emulates the two Steam Web API endpoints the app uses. The
// returned counter is the number of ResolveVanityURL calls made.
func fakeSteam(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var vanityCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case strings.Contains(r.URL.Path, "ResolveVanityURL"):
			vanityCalls.Add(1)
			switch q.Get("vanityurl") {
			case "gabelogannewell":
				w.Write([]byte(`{"response":{"steamid":"` + gabeID64 + `","success":1}}`))
			case "boom":
				w.WriteHeader(http.StatusInternalServerError)
			case "malformed": // Steam claims success but sends garbage
				w.Write([]byte(`{"response":{"steamid":"notanumber","success":1}}`))
			case "groupvanity": // Steam claims success but sends a group ID
				w.Write([]byte(`{"response":{"steamid":"103582791429521408","success":1}}`))
			default:
				w.Write([]byte(`{"response":{"success":42,"message":"No match"}}`))
			}
		case strings.Contains(r.URL.Path, "GetPlayerSummaries"):
			var players []map[string]any
			for _, id := range strings.Split(q.Get("steamids"), ",") {
				players = append(players, map[string]any{
					"steamid":        id,
					"personaname":    "Rabscuttle",
					"profileurl":     "https://steamcommunity.com/id/gabelogannewell/",
					"avatarfull":     "https://avatars.example/gabe_full.jpg",
					"realname":       "Gabe Newell",
					"loccountrycode": "US",
					"timecreated":    1063407589,
				})
			}
			json.NewEncoder(w).Encode(map[string]any{"response": map[string]any{"players": players}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &vanityCalls
}

func newTestRouter(t *testing.T) http.Handler {
	t.Helper()
	h, _ := newTestRouterWithSteam(t)
	return h
}

func newTestRouterWithSteam(t *testing.T) (http.Handler, *atomic.Int32) {
	t.Helper()
	mr := miniredis.RunT(t)
	t.Setenv("REDIS_URI", "redis://"+mr.Addr())
	store := db.NewRedis()
	t.Cleanup(func() { store.Close() })

	api := steamapi.New("test-key")
	steam, vanityCalls := fakeSteam(t)
	api.BaseURL = steam.URL
	t.Cleanup(api.Close)

	return GetRouter(api, &store), vanityCalls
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
	apiMsg    string // Error in the /api/resolve JSON
	userMsg   string // error shown on the index page by /resolve
}{
	{"", http.StatusBadRequest, "", "missing query parameter q", "Enter a SteamID or custom URL"},
	{"   ", http.StatusBadRequest, "", "missing query parameter q", "Enter a SteamID or custom URL"},
	{"STEAM_0:1:abc", http.StatusBadRequest, "", "unknown query type", "Failed to parse query, unknown query type"},
	// Matches a pattern, but the ID itself is invalid.
	{"https://steamcommunity.com/profiles/1", http.StatusBadRequest, "Steam Profile URL", "invalid query", "Failed to parse query"},
	{"STEAM_0:0:4611686018427387904", http.StatusBadRequest, "SteamID32", "invalid query", "Failed to parse query"},
	{"[U:1:0]", http.StatusBadRequest, "SteamID3", "invalid query", "Failed to parse query"},
	{"nobodyhasthisname", http.StatusNotFound, "Custom URL Name", "no matching steam user", "Failed to resolve query as Custom URL Name"},
	{"boom", http.StatusBadGateway, "Custom URL Name", "failed to contact steam api", "Failed to contact Steam, try again later"},
	// Steam says success but returns an unusable ID: upstream fault, not 400.
	{"malformed", http.StatusBadGateway, "Custom URL Name", "failed to contact steam api", "Failed to contact Steam, try again later"},
	{"groupvanity", http.StatusBadGateway, "Custom URL Name", "failed to contact steam api", "Failed to contact Steam, try again later"},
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
			assert.Equal(t, "application/json", user.Header().Get("Content-Type"))
			assert.Contains(t, user.Header().Get("Cache-Control"), "max-age=604800")
			var body map[string]any
			require.NoError(t, json.Unmarshal(user.Body.Bytes(), &body))
			assert.Equal(t, map[string]any{
				"Username":    "Rabscuttle",
				"Avatar":      "https://avatars.example/gabe_full.jpg",
				"CustomURL":   "https://steamcommunity.com/id/gabelogannewell/",
				"ProfileURL":  "https://steamcommunity.com/profiles/" + gabeID64,
				"RealName":    "Gabe Newell",
				"SteamID32":   "STEAM_0:0:11101",
				"SteamID64":   gabeID64,
				"SteamID3":    "[U:1:22202]",
				"Location":    "US",
				"CreatedAt":   body["CreatedAt"], // local-timezone dependent; checked below
				"LastUpdated": body["LastUpdated"],
				"Error":       "",
			}, body)
			assert.Contains(t, body["CreatedAt"], "2003")
			assert.NotEmpty(t, body["LastUpdated"])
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
			assert.Equal(t, c.apiMsg, body["Error"])
			assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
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
			assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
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
			assert.Equal(t, c.userMsg, loc.Query().Get("error"))
			assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
			if c.q != "" {
				assert.Equal(t, c.q, loc.Query().Get("q"), "query is kept so the search box is pre-filled")
			}

			// The index renders the error and pre-fills the search box.
			page := get(t, h, loc.String()).Body.String()
			assert.Contains(t, page, `class="error">&#8226; `+template.HTMLEscapeString(c.userMsg)+`</p>`)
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

func TestResolveRejectsLongQueriesWithoutCallingSteam(t *testing.T) {
	h, vanityCalls := newTestRouterWithSteam(t)

	atLimit := strings.Repeat("a", maxQueryLen) // valid vanity syntax, so it reaches Steam
	rec := get(t, h, "/api/resolve?q="+atLimit)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	require.EqualValues(t, 1, vanityCalls.Load(), "a query at the limit is still resolved")

	tooLong := strings.Repeat("a", maxQueryLen+1)
	rec = get(t, h, "/api/resolve?q="+tooLong)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.JSONEq(t, `{"Error":"query too long (max 128 bytes)"}`, rec.Body.String())

	rec = get(t, h, "/resolve?q="+tooLong)
	require.Equal(t, http.StatusFound, rec.Code)
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "Query is too long", loc.Query().Get("error"))
	assert.False(t, loc.Query().Has("q"), "long query must not be echoed into the redirect")

	assert.EqualValues(t, 1, vanityCalls.Load(), "too-long queries must not reach Steam")
}

func TestUserAPIRejectsInvalidIDs(t *testing.T) {
	h := newTestRouter(t)
	for _, id := range []string{"notanid", "+" + gabeID64, "103582791429521408", "76561197960265728", "1"} {
		t.Run(id, func(t *testing.T) {
			rec := get(t, h, "/api/user/"+url.PathEscape(id))
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			assert.JSONEq(t, `{"Error":"invalid steamid64"}`, rec.Body.String())
		})
	}
}

func TestUserPageRedirectsInvalidIDsToIndex(t *testing.T) {
	h := newTestRouter(t)
	rec := get(t, h, "/user/notanid")
	require.Equal(t, http.StatusFound, rec.Code)
	assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "/", loc.Path)
	assert.Equal(t, "Invalid SteamID64", loc.Query().Get("error"))
	assert.Equal(t, "notanid", loc.Query().Get("q"))

	rec = get(t, h, "/user/"+strings.Repeat("9", maxQueryLen+1))
	require.Equal(t, http.StatusFound, rec.Code)
	loc, err = url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.False(t, loc.Query().Has("q"), "long input must not be echoed into the redirect")
}

func TestUserPageCachedForAWeek(t *testing.T) {
	h := newTestRouter(t)
	rec := get(t, h, "/user/"+gabeID64)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Cache-Control"), "max-age=604800")
	assert.Contains(t, rec.Body.String(), "Rabscuttle")
}

func TestIDRouteDecodesPathOnce(t *testing.T) {
	h := newTestRouter(t)
	cases := map[string]string{
		"/id/gabelogannewell":    "gabelogannewell",
		"/id/a%26b%3Dc":          "a&b=c", // RawPath set: chi returns the escaped form
		"/id/a%25b":              "a%b",   // RawPath empty: chi returns the decoded form
		"/id/a%2541":             "a%41",  // must not be decoded twice (to "aA")
		"/id/%E6%97%A5%E6%9C%AC": "日本",
		"/id/x&error=Pwned":      "x&error=Pwned", // can't inject extra params
	}
	for target, want := range cases {
		t.Run(target, func(t *testing.T) {
			rec := get(t, h, target)
			require.Equal(t, http.StatusSeeOther, rec.Code)
			loc, err := url.Parse(rec.Header().Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, want, loc.Query().Get("q"))
			assert.False(t, loc.Query().Has("error"))

			page := get(t, h, loc.String()).Body.String()
			assert.Contains(t, page, `value="`+template.HTMLEscapeString(want)+`"`)
		})
	}
}

func TestIndexPrefersQOverLegacySearch(t *testing.T) {
	h := newTestRouter(t)
	page := get(t, h, "/?q=new&search=old").Body.String()
	assert.Contains(t, page, `value="new"`)
	assert.NotContains(t, page, `value="old"`)
}
