package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ───── WeTrakr API 错误 ─────

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("WeTrakr API %d: %s (%s)", e.Status, e.Message, e.Code)
	}
	if e.Code != "" {
		return fmt.Sprintf("WeTrakr API %d: %s", e.Status, e.Code)
	}
	if e.Message != "" {
		return fmt.Sprintf("WeTrakr API %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("WeTrakr API %d", e.Status)
}

func apiErrorCode(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// ───── WeTrakr 客户端 ─────

type wtClient struct {
	base      string
	userAgent string
	hc        *http.Client
}

func newWTClient(base, version string) *wtClient {
	if strings.TrimSpace(base) == "" {
		base = "https://api.wetrakr.com"
	}
	return &wtClient{
		base:      strings.TrimRight(strings.TrimSpace(base), "/"),
		userAgent: "WeTrakr-NovaEmby/" + version,
		hc:        &http.Client{Timeout: 60 * time.Second},
	}
}

type syncContext struct {
	Token         string
	UserID        string
	UserName      string
	ServerID      string
	ServerName    string
	ServerVersion string
}

func (c *wtClient) do(ctx context.Context, method, path string, body any, sctx *syncContext) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sctx != nil {
		req.Header.Set("Authorization", "Bearer "+sctx.Token)
		req.Header.Set("X-Emby-User-Id", sctx.UserID)
		req.Header.Set("X-Emby-User-Name", sctx.UserName)
		if sctx.ServerID != "" {
			req.Header.Set("X-Emby-Server-Id", sctx.ServerID)
		}
		if sctx.ServerName != "" {
			req.Header.Set("X-Emby-Server-Name", sctx.ServerName)
		}
		if sctx.ServerVersion != "" {
			req.Header.Set("X-Emby-Server-Version", sctx.ServerVersion)
		}
		req.Header.Set("X-WeTrakr-Plugin-Version", strings.TrimPrefix(strings.TrimPrefix(c.userAgent, "WeTrakr-NovaEmby/"), "WeTrakr-Emby-Official/"))
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return nil, &apiError{Status: res.StatusCode, Code: e.Error, Message: e.Message}
	}
	return data, nil
}

func (c *wtClient) doJSON(ctx context.Context, method, path string, body any, sctx *syncContext, out any) error {
	data, err := c.do(ctx, method, path, body, sctx)
	if err != nil {
		return err
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// ───── 设备码登录 ─────

type deviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type deviceTokenResponse struct {
	AccessToken string `json:"access_token"`
	Username    string `json:"username"`
	Error       string `json:"error"`
}

func (c *wtClient) requestDeviceCode(ctx context.Context) (*deviceCodeResponse, error) {
	var out deviceCodeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/oauth/device/code?platform=emby", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// pollDeviceToken 返回 (nil, nil) 表示还在等待用户确认。
func (c *wtClient) pollDeviceToken(ctx context.Context, deviceCode string) (*deviceTokenResponse, error) {
	var out deviceTokenResponse
	err := c.doJSON(ctx, http.MethodPost, "/oauth/device/token", map[string]string{"device_code": deviceCode}, nil, &out)
	if err != nil {
		code := apiErrorCode(err)
		if code == "authorization_pending" || code == "slow_down" {
			return nil, nil
		}
		return nil, err
	}
	if out.Error == "authorization_pending" || out.Error == "slow_down" {
		return nil, nil
	}
	return &out, nil
}

// ───── 实时播放上报 ─────

type providerIDs struct {
	Imdb string `json:"imdb"`
	Tmdb string `json:"tmdb"`
	Tvdb string `json:"tvdb"`
}

type scrobblePayload struct {
	Event             string       `json:"event"`
	UserID            string       `json:"user_id"`
	UserName          string       `json:"user_name"`
	IsOwner           bool         `json:"is_owner"`
	ItemID            string       `json:"item_id"`
	ItemType          string       `json:"item_type"`
	Name              string       `json:"name"`
	ProviderIDs       providerIDs  `json:"provider_ids"`
	SeriesName        string       `json:"series_name,omitempty"`
	SeriesProviderIDs *providerIDs `json:"series_provider_ids,omitempty"`
	Season            *int         `json:"season,omitempty"`
	Episode           *int         `json:"episode,omitempty"`
	PositionTicks     int64        `json:"position_ticks"`
	RuntimeTicks      int64        `json:"runtime_ticks"`
	IsPaused          bool         `json:"is_paused"`
	Played            bool         `json:"played"`
	IsFavorite        *bool        `json:"is_favorite,omitempty"`
	UserRating        *float64     `json:"user_rating,omitempty"`
	SaveReason        string       `json:"save_reason,omitempty"`
}

func (c *wtClient) sendScrobble(ctx context.Context, token string, p *scrobblePayload) error {
	return c.doJSON(ctx, http.MethodPost, "/webhooks/emby/"+url.PathEscape(token), p, nil, nil)
}

// ───── 同步 API 的 DTO ─────

type extIDs struct {
	Tmdb *int64 `json:"tmdb,omitempty"`
	Imdb string `json:"imdb,omitempty"`
	Tvdb *int64 `json:"tvdb,omitempty"`
}

func (e extIDs) empty() bool {
	return e.Tmdb == nil && e.Imdb == "" && e.Tvdb == nil
}

type syncSettings struct {
	ImportWatched   bool `json:"import_watched"`
	ImportProgress  bool `json:"import_progress"`
	ImportRatings   bool `json:"import_ratings"`
	ImportFavorites bool `json:"import_favorites"`
	PushWatched     bool `json:"push_watched"`
	PushProgress    bool `json:"push_progress"`
	PushRatings     bool `json:"push_ratings"`
	PushFavorites   bool `json:"push_favorites"`
	PushPlanning    bool `json:"push_planning"`
}

// UnmarshalJSON 让缺失的字段保持 true（与原插件 DTO 的默认值一致）。
func (s *syncSettings) UnmarshalJSON(b []byte) error {
	type alias syncSettings
	v := alias{
		ImportWatched: true, ImportProgress: true, ImportRatings: true, ImportFavorites: true,
		PushWatched: true, PushProgress: true, PushRatings: true, PushFavorites: true, PushPlanning: true,
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*s = syncSettings(v)
	return nil
}

type statusSettings struct {
	Sync *syncSettings `json:"sync"`
}

type statusResponse struct {
	Username   string          `json:"username"`
	Settings   *statusSettings `json:"settings"`
	ServerTime time.Time       `json:"server_time"`
	MaxBatch   int             `json:"max_batch"`
}

type watchedState struct {
	IsWatched     bool       `json:"is_watched"`
	PlayCount     int        `json:"play_count"`
	LastWatchedAt *time.Time `json:"last_watched_at"`
	Unknown       bool       `json:"unknown"`
}

type titleRow struct {
	Type            string        `json:"type"`
	Ids             extIDs        `json:"ids"`
	SeriesIds       extIDs        `json:"series_ids"`
	Season          *int          `json:"season"`
	Episode         *int          `json:"episode"`
	Watched         *watchedState `json:"watched"`
	ExplicitUnwatch bool          `json:"explicit_unwatch"`
	Planning        bool          `json:"planning"`
	Rating          *float64      `json:"rating"`
	Favorite        bool          `json:"favorite"`
}

type inProgressRow struct {
	Type       string     `json:"type"`
	Ids        extIDs     `json:"ids"`
	SeriesIds  extIDs     `json:"series_ids"`
	Season     *int       `json:"season"`
	Episode    *int       `json:"episode"`
	Percent    float64    `json:"percent"`
	PositionMs *int64     `json:"position_ms"`
	RuntimeS   *int64     `json:"runtime_s"`
	UpdatedAt  *time.Time `json:"updated_at"`
}

type snapshotPage struct {
	Section     string     `json:"section"`
	Titles      []titleRow `json:"titles"`
	NextCursor  string     `json:"next_cursor"`
	CursorSince *time.Time `json:"cursor_since"`
}

type changesPage struct {
	Since      time.Time       `json:"since"`
	NextSince  time.Time       `json:"next_since"`
	HasMore    bool            `json:"has_more"`
	Unchanged  bool            `json:"unchanged"`
	Titles     []titleRow      `json:"titles"`
	InProgress []inProgressRow `json:"in_progress"`
	Settings   *statusSettings `json:"settings"`
	MaxBatch   *int            `json:"max_batch"`
}

type importAccepted struct {
	JobID       string `json:"job_id"`
	Batch       int    `json:"batch"`
	Accepted    int    `json:"accepted"`
	Rejected    int    `json:"rejected"`
	Status      string `json:"status"`
	BatchesDone int    `json:"batches_done"`
	Error       string `json:"error"`
}

type importJobStatus struct {
	JobID           string `json:"job_id"`
	Status          string `json:"status"`
	BatchesDone     int    `json:"batches_done"`
	BatchesReceived int    `json:"batches_received"`
	Error           string `json:"error"`
}

type serverInfoPayload struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type importBatch struct {
	SessionID string            `json:"session_id"`
	Mode      string            `json:"mode"`
	Final     bool              `json:"final"`
	Server    serverInfoPayload `json:"server"`
	Items     []map[string]any  `json:"items"`
}

func (c *wtClient) getStatus(ctx context.Context, sctx *syncContext) (*statusResponse, error) {
	var out statusResponse
	if err := c.doJSON(ctx, http.MethodGet, "/integrations/emby/status", nil, sctx, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *wtClient) postImport(ctx context.Context, sctx *syncContext, b *importBatch) (*importAccepted, error) {
	var out importAccepted
	if err := c.doJSON(ctx, http.MethodPost, "/integrations/emby/import", b, sctx, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *wtClient) getImportJob(ctx context.Context, sctx *syncContext, jobID string) (*importJobStatus, error) {
	var out importJobStatus
	if err := c.doJSON(ctx, http.MethodGet, "/integrations/emby/import/"+url.PathEscape(jobID), nil, sctx, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *wtClient) getSnapshot(ctx context.Context, sctx *syncContext, section, cursor string) (*snapshotPage, error) {
	path := "/integrations/emby/snapshot?section=" + url.QueryEscape(section)
	if cursor != "" {
		path += "&cursor=" + url.QueryEscape(cursor)
	}
	var out snapshotPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, sctx, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *wtClient) getChanges(ctx context.Context, sctx *syncContext, since time.Time, full bool) (*changesPage, error) {
	path := "/integrations/emby/changes?since=" + url.QueryEscape(since.UTC().Format(time.RFC3339Nano))
	if full {
		path += "&full=1"
	}
	var out changesPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, sctx, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
