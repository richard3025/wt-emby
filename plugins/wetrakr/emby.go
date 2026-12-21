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
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

// embyClient 通过 NovaEmby 的 Emby 兼容接口读写用户数据（需要管理员 API Key）。
type embyClient struct {
	base string
	key  string
	hc   *http.Client
}

// embyHTTPClient 访问本机 NovaEmby 时明确不走代理：宿主的 HTTP_PROXY 可能用于刮削外网，
// 把 127.0.0.1 的请求交给代理会失败（参考 playback-reporting 的做法）。
var embyHTTPClient = func() *http.Client {
	tr, _ := http.DefaultTransport.(*http.Transport)
	if tr != nil {
		tr = tr.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.Proxy = nil
	return &http.Client{Timeout: 60 * time.Second, Transport: tr}
}()

func newEmbyClient(cfg sdk.Config) *embyClient {
	base := strings.TrimSpace(cfg.String("serverUrl"))
	key := strings.TrimSpace(cfg.String("apiKey"))
	if base == "" || key == "" {
		return nil
	}
	return &embyClient{
		base: strings.TrimRight(base, "/"),
		key:  key,
		hc:   embyHTTPClient,
	}
}

type embyUser struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Policy struct {
		IsAdministrator bool `json:"IsAdministrator"`
	} `json:"Policy"`
}

type embyLibrary struct {
	Name           string   `json:"Name"`
	Locations      []string `json:"Locations"`
	CollectionType string   `json:"CollectionType"`
	ItemID         string   `json:"ItemId"`
	ID             string   `json:"Id"`
	GUID           string   `json:"Guid"`
}

type embyUserData struct {
	Played                bool       `json:"Played"`
	PlayCount             int        `json:"PlayCount"`
	PlaybackPositionTicks int64      `json:"PlaybackPositionTicks"`
	LastPlayedDate        *time.Time `json:"LastPlayedDate"`
	IsFavorite            bool       `json:"IsFavorite"`
	Rating                *float64   `json:"Rating"`
	Likes                 *bool      `json:"Likes"`
}

type embyItem struct {
	ID                string            `json:"Id"`
	Name              string            `json:"Name"`
	Type              string            `json:"Type"`
	SeriesID          string            `json:"SeriesId"`
	SeriesName        string            `json:"SeriesName"`
	ParentIndexNumber *int              `json:"ParentIndexNumber"`
	IndexNumber       *int              `json:"IndexNumber"`
	ProviderIDs       map[string]string `json:"ProviderIds"`
	Path              string            `json:"Path"`
	ProductionYear    int               `json:"ProductionYear"`
	RunTimeTicks      *int64            `json:"RunTimeTicks"`
	LibraryID         string            `json:"LibraryId"`
	UserData          *embyUserData     `json:"UserData"`
}

func (it embyItem) userData() embyUserData {
	if it.UserData == nil {
		return embyUserData{}
	}
	return *it.UserData
}

func (c *embyClient) request(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Emby-Token", c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(data))
		if len(snippet) > 240 {
			snippet = snippet[:240]
		}
		return fmt.Errorf("NovaEmby API %s %s: HTTP %d %s", method, path, res.StatusCode, snippet)
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("NovaEmby API %s %s: 无法解析返回：%w", method, path, err)
	}
	return nil
}

func (c *embyClient) listUsers(ctx context.Context) ([]embyUser, error) {
	var users []embyUser
	if err := c.request(ctx, http.MethodGet, "/emby/Users", nil, nil, &users); err != nil {
		return nil, err
	}
	return users, nil
}

func (c *embyClient) listLibraries(ctx context.Context) ([]embyLibrary, error) {
	var libs []embyLibrary
	if err := c.request(ctx, http.MethodGet, "/emby/Library/VirtualFolders", nil, nil, &libs); err != nil {
		return nil, err
	}
	return libs, nil
}

// resolveUser 用链接里的 ID 或用户名找到对应的对外用户（Emby API 用的 ID）。
func (c *embyClient) resolveUser(ctx context.Context, link *link) (*embyUser, error) {
	users, err := c.listUsers(ctx)
	if err != nil {
		return nil, err
	}
	// 已知对外 User.Id 时优先用它：账号改名也不会失联。
	if link.ExternalID != "" {
		if u, err := pickUser(users, link.ExternalID, ""); err == nil {
			return u, nil
		}
	}
	return pickUser(users, link.UserID, link.UserName)
}

func pickUser(users []embyUser, id, name string) (*embyUser, error) {
	for i := range users {
		if users[i].ID != "" && users[i].ID == id {
			return &users[i], nil
		}
	}
	name = strings.TrimSpace(name)
	if name != "" {
		for i := range users {
			if strings.EqualFold(strings.TrimSpace(users[i].Name), name) {
				return &users[i], nil
			}
		}
	}
	return nil, errors.New("在 NovaEmby 中找不到对应用户（请确认用户名未改）")
}

func (c *embyClient) allItems(ctx context.Context, userID string, query url.Values) ([]embyItem, error) {
	q := url.Values{}
	for k, v := range query {
		q[k] = append([]string(nil), v...)
	}
	if q.Get("Recursive") == "" {
		q.Set("Recursive", "true")
	}
	if q.Get("Limit") == "" {
		q.Set("Limit", "500")
	}
	limit, _ := strconv.Atoi(q.Get("Limit"))
	if limit <= 0 {
		limit = 500
	}
	var out []embyItem
	start := 0
	for page := 0; page < 2000; page++ {
		q.Set("StartIndex", strconv.Itoa(start))
		var res struct {
			Items            []embyItem `json:"Items"`
			TotalRecordCount int        `json:"TotalRecordCount"`
		}
		path := "/emby/Users/" + url.PathEscape(userID) + "/Items"
		if err := c.request(ctx, http.MethodGet, path, q, nil, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Items...)
		if len(res.Items) == 0 {
			break
		}
		start += len(res.Items)
		if res.TotalRecordCount > 0 && start >= res.TotalRecordCount {
			break
		}
		if len(res.Items) < limit {
			break
		}
	}
	return out, nil
}

func (c *embyClient) movies(ctx context.Context, userID string) ([]embyItem, error) {
	q := url.Values{}
	q.Set("IncludeItemTypes", "Movie")
	q.Set("Fields", "ProviderIds,Path")
	return c.allItems(ctx, userID, q)
}

func (c *embyClient) series(ctx context.Context, userID string) ([]embyItem, error) {
	q := url.Values{}
	q.Set("IncludeItemTypes", "Series")
	q.Set("Fields", "ProviderIds,Path")
	return c.allItems(ctx, userID, q)
}

// interestingItems 返回有观看/续播/收藏状态，或被点过赞的条目。
//
// 注意：NovaEmby 的 Filters 是「同时满足」语义（AND），传
// IsPlayed,IsFavorite,IsResumable 会得到 0 条。这里逐个筛选条件查询再按条目
// ID 合并（等价于 OR），每页只取需要的字段。
func (c *embyClient) interestingItems(ctx context.Context, userID string) ([]embyItem, error) {
	base := func() url.Values {
		q := url.Values{}
		q.Set("IncludeItemTypes", "Movie,Episode,Series")
		q.Set("Fields", "ProviderIds,Path")
		return q
	}
	seen := map[string]bool{}
	var out []embyItem
	var firstErr error
	ok := 0
	for _, filter := range []string{"IsPlayed", "IsFavorite", "IsResumable", "Likes"} {
		q := base()
		q.Set("Filters", filter)
		items, err := c.allItems(ctx, userID, q)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		ok++
		for _, it := range items {
			if it.ID == "" || seen[it.ID] {
				continue
			}
			seen[it.ID] = true
			out = append(out, it)
		}
	}
	if ok == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func (c *embyClient) episodesOf(ctx context.Context, userID, seriesID string) ([]embyItem, error) {
	q := url.Values{}
	q.Set("UserId", userID)
	q.Set("Fields", "ProviderIds,Path")
	path := "/emby/Shows/" + url.PathEscape(seriesID) + "/Episodes"
	var res struct {
		Items []embyItem `json:"Items"`
	}
	if err := c.request(ctx, http.MethodGet, path, q, nil, &res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (c *embyClient) getItem(ctx context.Context, userID, itemID string) (*embyItem, error) {
	q := url.Values{}
	q.Set("Fields", "ProviderIds,Path")
	var it embyItem
	path := "/emby/Users/" + url.PathEscape(userID) + "/Items/" + url.PathEscape(itemID)
	if err := c.request(ctx, http.MethodGet, path, q, nil, &it); err != nil {
		return nil, err
	}
	return &it, nil
}

func (c *embyClient) findByProviderID(ctx context.Context, userID, providerValue, itemTypes string) ([]embyItem, error) {
	q := url.Values{}
	q.Set("AnyProviderIdEquals", providerValue)
	q.Set("IncludeItemTypes", itemTypes)
	q.Set("Fields", "ProviderIds,Path")
	q.Set("Limit", "50")
	return c.allItems(ctx, userID, q)
}

type embyUserDataWrite struct {
	Played                bool       `json:"Played"`
	PlayCount             int        `json:"PlayCount"`
	IsFavorite            bool       `json:"IsFavorite"`
	LastPlayedDate        *time.Time `json:"LastPlayedDate"`
	PlaybackPositionTicks int64      `json:"PlaybackPositionTicks"`
	Rating                *float64   `json:"Rating"`
}

func (c *embyClient) saveUserData(ctx context.Context, userID, itemID string, ud embyUserData) error {
	body := embyUserDataWrite{
		Played:                ud.Played,
		PlayCount:             ud.PlayCount,
		IsFavorite:            ud.IsFavorite,
		LastPlayedDate:        ud.LastPlayedDate,
		PlaybackPositionTicks: ud.PlaybackPositionTicks,
		Rating:                ud.Rating,
	}
	path := "/emby/Users/" + url.PathEscape(userID) + "/Items/" + url.PathEscape(itemID) + "/UserData"
	return c.request(ctx, http.MethodPost, path, nil, body, nil)
}

func (c *embyClient) setPlayed(ctx context.Context, userID, itemID string, played bool) error {
	path := "/emby/Users/" + url.PathEscape(userID) + "/PlayedItems/" + url.PathEscape(itemID)
	if !played {
		path += "/Delete"
	}
	return c.request(ctx, http.MethodPost, path, nil, nil, nil)
}

func (c *embyClient) setFavorite(ctx context.Context, userID, itemID string, favorite bool) error {
	path := "/emby/Users/" + url.PathEscape(userID) + "/FavoriteItems/" + url.PathEscape(itemID)
	if !favorite {
		path += "/Delete"
	}
	return c.request(ctx, http.MethodPost, path, nil, nil, nil)
}

// saveUserDataFallback 在整块 UserData 写入失败时，至少用专用接口同步「已看」和「收藏」。
func (c *embyClient) saveUserDataFallback(ctx context.Context, userID, itemID string, before, after embyUserData) error {
	playedChanged := before.Played != after.Played
	favChanged := before.IsFavorite != after.IsFavorite
	positionChanged := before.PlaybackPositionTicks != after.PlaybackPositionTicks
	ratingChanged := !sameRating(before.Rating, after.Rating)
	if !playedChanged && !favChanged {
		return errors.New("用户数据写入失败")
	}
	var firstErr error
	if playedChanged {
		if err := c.setPlayed(ctx, userID, itemID, after.Played); err != nil {
			firstErr = err
		}
	}
	if favChanged {
		if err := c.setFavorite(ctx, userID, itemID, after.IsFavorite); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if positionChanged || ratingChanged {
		return errors.New("续播点/评分未能写入，请检查 NovaEmby 是否支持 UserData 接口")
	}
	return nil
}

func extIDsFromProviders(m map[string]string) extIDs {
	val := func(name string) string {
		for k, v := range m {
			if strings.EqualFold(k, name) {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	var e extIDs
	if v := val("Tmdb"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			e.Tmdb = &n
		}
	}
	if v := strings.ToLower(val("Imdb")); strings.HasPrefix(v, "tt") {
		e.Imdb = v
	}
	if v := val("Tvdb"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			e.Tvdb = &n
		}
	}
	return e
}

func providerIDsFromProviders(m map[string]string) providerIDs {
	get := func(name string) string {
		for k, v := range m {
			if strings.EqualFold(k, name) {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	return providerIDs{Imdb: get("Imdb"), Tmdb: get("Tmdb"), Tvdb: get("Tvdb")}
}

func sameRating(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	d := *a - *b
	if d < 0 {
		d = -d
	}
	return d < 0.01
}
