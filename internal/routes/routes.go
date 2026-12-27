package routes

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi"
	"github.com/go-chi/chi/middleware"
	"github.com/plally/steamid"
	"github.com/plally/steamid.id/internal/db"
	"github.com/plally/steamid.id/internal/matching"
	"github.com/plally/steamid.id/internal/responses"
	"github.com/plally/steamid.id/internal/steamapi"
)

//go:embed public/*
var resources embed.FS

type routeState struct {
	steamAPI *steamapi.SteamAPI
	tpl      *template.Template
	db       *db.RedisStore
}

// maxQueryLen caps resolve queries. The longest valid input is a custom URL
// ("https://steamcommunity.com/id/" + up to 32 chars + "/", ~63 bytes), so
// anything longer can't match and shouldn't be sent to Steam, logged, or
// echoed back into redirect URLs.
const maxQueryLen = 128

// pathParam returns a decoded URL path parameter. chi returns the raw,
// still-escaped segment when the request has a distinct RawPath (e.g.
// "a%26b"), and the already-decoded one otherwise.
func pathParam(r *http.Request, name string) string {
	v := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return v
	}
	if decoded, err := url.PathUnescape(v); err == nil {
		return decoded
	}
	return v
}

// resolveError describes why a query couldn't be resolved to a SteamID.
type resolveError struct {
	Status    int    // HTTP status for the JSON API
	APIMsg    string // message for the JSON API
	UserMsg   string // message shown on the HTML index page
	MatchedAs string // which query type matched, if any
}

// resolveQuery turns any supported query (SteamID64/32/3, profile URL,
// custom URL or vanity name) into a SteamID. It is shared by /resolve and
// /api/resolve so both behave identically.
func (s *routeState) resolveQuery(ctx context.Context, query string) (steamid.SteamID, *resolveError) {
	if strings.TrimSpace(query) == "" {
		return 0, &resolveError{
			Status:  http.StatusBadRequest,
			APIMsg:  "missing query parameter q",
			UserMsg: "Enter a SteamID or custom URL",
		}
	}
	if len(query) > maxQueryLen {
		return 0, &resolveError{
			Status:  http.StatusBadRequest,
			APIMsg:  fmt.Sprintf("query too long (max %d bytes)", maxQueryLen),
			UserMsg: "Query is too long",
		}
	}

	resp, err := matching.ParseSteamQuery(ctx, matching.ParseRequest{
		API:   s.steamAPI,
		Query: query,
	})
	if err != nil {
		if errors.Is(err, matching.ErrUpstream) {
			slog.With("query", query, "err", err).Error("steam api error while resolving query")
			return 0, &resolveError{
				Status:    http.StatusBadGateway,
				APIMsg:    "failed to contact steam api",
				UserMsg:   "Failed to contact Steam, try again later",
				MatchedAs: resp.Name,
			}
		}
		return 0, &resolveError{
			Status:    http.StatusBadRequest,
			APIMsg:    "invalid query",
			UserMsg:   "Failed to parse query",
			MatchedAs: resp.Name,
		}
	}

	if resp.SteamID == 0 {
		if resp.Name == "" {
			return 0, &resolveError{
				Status:  http.StatusBadRequest,
				APIMsg:  "unknown query type",
				UserMsg: "Failed to parse query, unknown query type",
			}
		}
		return 0, &resolveError{
			Status:    http.StatusNotFound,
			APIMsg:    "no matching steam user",
			UserMsg:   fmt.Sprintf("Failed to resolve query as %v", resp.Name),
			MatchedAs: resp.Name,
		}
	}

	return resp.SteamID, nil
}

// getResolve redirects to the player page for any supported query, or back
// to the index with an error.
//
//	GET /resolve?q=<query>
func (s *routeState) getResolve(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	responses.CacheControlNoCache(w, r)

	id, rerr := s.resolveQuery(r.Context(), query)
	if rerr != nil {
		v := url.Values{"error": {rerr.UserMsg}}
		if query != "" && len(query) <= maxQueryLen {
			v.Set("q", query)
		}
		http.Redirect(w, r, "/?"+v.Encode(), http.StatusFound)
		return
	}

	http.Redirect(w, r, "/user/"+id.SteamID64String(), http.StatusFound)
}

// handlePostSearch is the legacy form target. The index page is cached for
// months, so old copies may still POST here; forward them to /resolve.
func (s *routeState) handlePostSearch(w http.ResponseWriter, r *http.Request) {
	v := url.Values{"q": {r.FormValue("search")}}
	http.Redirect(w, r, "/resolve?"+v.Encode(), http.StatusSeeOther)
}

// indexSearchValue is the text to pre-fill in the search box. "search" is
// the old parameter name, kept so existing /?search= links still work.
func indexSearchValue(r *http.Request) string {
	if q := r.URL.Query().Get("q"); q != "" {
		return q
	}
	return r.URL.Query().Get("search")
}

type IndexData struct {
	Error  string
	Search string
}

func (s *routeState) handleGetIndex(w http.ResponseWriter, r *http.Request) {
	responses.CacheControlCache6Month(w, r)

	err := s.tpl.ExecuteTemplate(w, "index.html", IndexData{
		Error:  r.URL.Query().Get("error"),
		Search: indexSearchValue(r),
	})
	if err != nil {
		slog.With("err", err).Error("failed to execute template")
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
}

type PlayerData struct {
	Search      string `json:",omitempty"`
	Username    string
	Avatar      string
	CustomURL   string
	ProfileURL  string
	RealName    string
	SteamID32   string
	SteamID64   string
	SteamID3    string
	Location    string
	CreatedAt   string
	LastUpdated string
	Error       string
}

func (s *routeState) getPlayerSummary(ctx context.Context, steamID64 string) (*db.PlayerData, error) {
	dbData, err := s.db.GetPlayerData(ctx, steamID64)
	if err != nil {
		return nil, err
	}
	if dbData != nil && dbData.Username == "" && dbData.LastUpdated < time.Now().Add(-1*time.Minute).Unix() {
		slog.With("steamid", steamID64).Info("DB data is invalid and cached more than 10 minutes ago, fetching from API")
		dbData = nil
	} else if dbData != nil {
		return dbData, nil
	}

	ply, err := s.steamAPI.GetPlayerSummary(ctx, steamID64)
	if err != nil {
		return nil, err
	}

	data := db.PlayerData{
		Username:  ply.PersonaName,
		Avatar:    ply.Avatarfull,
		CustomURL: ply.ProfileURL,
		RealName:  ply.Realname,
		SteamID64: steamID64,
		Location:  ply.Loccountrycode,
		CreatedAt: int64(ply.Timecreated),

		LastUpdated: time.Now().Unix(),
	}

	err = s.db.SetPlayerData(ctx, steamID64, data)
	if err != nil {
		return nil, err
	}

	return &data, nil
}

// buildPlayerData looks up (cached) player info for steamID and formats it
// the way both the HTML pages and the JSON API present it.
func (s *routeState) buildPlayerData(ctx context.Context, steamID steamid.SteamID) (PlayerData, error) {
	ply, err := s.getPlayerSummary(ctx, steamID.SteamID64String())
	if err != nil {
		return PlayerData{}, err
	}
	return PlayerData{
		Username:    ply.Username,
		Avatar:      ply.Avatar,
		CustomURL:   ply.CustomURL,
		ProfileURL:  fmt.Sprintf("https://steamcommunity.com/profiles/%s", ply.SteamID64),
		CreatedAt:   time.Unix(ply.CreatedAt, 0).Format(time.ANSIC),
		RealName:    ply.RealName,
		SteamID32:   steamID.SteamID32String(),
		SteamID64:   steamID.SteamID64String(),
		Location:    ply.Location,
		SteamID3:    steamID.SteamID3String(),
		LastUpdated: time.Unix(ply.LastUpdated, 0).Format(time.RFC3339),
	}, nil
}

type apiError struct {
	Error     string
	MatchedAs string `json:",omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// getResolveAPI is the JSON twin of /resolve: it redirects to
// /api/user/{steamid64} for any supported query, or returns a JSON error.
//
//	GET /api/resolve?q=<query>
func (s *routeState) getResolveAPI(w http.ResponseWriter, r *http.Request) {
	responses.CacheControlNoCache(w, r)

	id, rerr := s.resolveQuery(r.Context(), r.URL.Query().Get("q"))
	if rerr != nil {
		writeJSON(w, rerr.Status, apiError{Error: rerr.APIMsg, MatchedAs: rerr.MatchedAs})
		return
	}

	http.Redirect(w, r, "/api/user/"+id.SteamID64String(), http.StatusFound)
}

func (s *routeState) getUserAPI(w http.ResponseWriter, r *http.Request) {
	steamID64 := chi.URLParam(r, "steamid")
	log := slog.With("steamid", steamID64)
	ctx := r.Context()
	steamID, err := steamid.SteamID64(steamID64)
	if err != nil {
		// Client error: not logged, since the input is untrusted.
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid steamid64"})
		return
	}

	data, err := s.buildPlayerData(ctx, steamID)
	if err != nil {
		log.With("err", err).Error("failed to get player summary")
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal server error"})
		return
	}
	responses.CacheControlCacheForWeek(w, r)
	writeJSON(w, http.StatusOK, data)
}

func (s *routeState) getUser(w http.ResponseWriter, r *http.Request) {
	steamID64 := chi.URLParam(r, "steamid")
	log := slog.With("steamid", steamID64)
	ctx := r.Context()
	steamID, err := steamid.SteamID64(steamID64)
	if err != nil {
		// Client error: send them back to the index, like /resolve does.
		responses.CacheControlNoCache(w, r)
		v := url.Values{"error": {"Invalid SteamID64"}}
		if len(steamID64) <= maxQueryLen {
			v.Set("q", steamID64)
		}
		http.Redirect(w, r, "/?"+v.Encode(), http.StatusFound)
		return
	}

	data, err := s.buildPlayerData(ctx, steamID)
	if err != nil {
		log.With("err", err).Error("failed to get player summary")
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	responses.CacheControlCacheForWeek(w, r)

	err = s.tpl.ExecuteTemplate(w, "user.html", data)
	if err != nil {
		log.With("err", err).Error("failed to execute template")
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
}

func GetRouter(steamAPI *steamapi.SteamAPI, db *db.RedisStore) *chi.Mux {
	tpl, err := template.ParseFS(resources, "public/index.html", "public/user.html", "public/components.html")
	if err != nil {
		log.Fatal(err)
	}

	r := chi.NewRouter()
	r.Use(middleware.Logger)
	s := &routeState{
		steamAPI: steamAPI,
		tpl:      tpl,
		db:       db,
	}

	r.Get("/", s.handleGetIndex)
	r.Get("/resolve", s.getResolve)
	r.Get("/user/{steamid}", s.getUser)

	// JSON mirrors of the HTML routes above.
	r.Get("/api/resolve", s.getResolveAPI)
	r.Get("/api/user/{steamid}", s.getUserAPI)

	r.Post("/search", s.handlePostSearch) // legacy form target

	r.Get("/lookup/{steamid}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("/user/%s", chi.URLParam(r, "steamid")), http.StatusSeeOther)
	})
	r.Get("/profiles/{steamid}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("/user/%s", chi.URLParam(r, "steamid")), http.StatusSeeOther)
	})

	r.Get("/id/{customurl}", func(w http.ResponseWriter, r *http.Request) {
		v := url.Values{"q": {pathParam(r, "customurl")}}
		http.Redirect(w, r, "/?"+v.Encode(), http.StatusSeeOther)
	})

	fs, err := fs.Sub(resources, "public/static")
	if err != nil {
		panic(err)
	}

	fileServer := http.FileServer(http.FS(fs))

	r.Handle("/favicon.ico", fileServer)
	r.Handle("/static/*", fileServer)

	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})

	return r
}
