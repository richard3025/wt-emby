package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func (a *application) routes() map[string]sdk.HandlerFunc {
	return map[string]sdk.HandlerFunc{
		"GET /api/wetrakr/page":              func(h *sdk.Host, r *sdk.Request) *sdk.Response { return a.handlePage(h, r) },
		"GET /api/wetrakr/me":                func(h *sdk.Host, r *sdk.Request) *sdk.Response { return a.handleMe(h, r) },
		"POST /api/wetrakr/me/connect/start": func(h *sdk.Host, r *sdk.Request) *sdk.Response { return a.handleSelfConnectStart(h, r) },
		"POST /api/wetrakr/me/connect/poll":  func(h *sdk.Host, r *sdk.Request) *sdk.Response { return a.handleSelfConnectPoll(h, r) },
		"POST /api/wetrakr/me/connect/cancel": func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			a.cancelConnect(a.selfKey(r))
			return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
		},
		"POST /api/wetrakr/me/disconnect": func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			id := a.selfKey(r)
			if id == "" {
				return fail(http.StatusUnauthorized, "未登录")
			}
			a.disconnect(id)
			return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
		},
		"POST /api/wetrakr/me/sync": func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			id, name, _ := a.userInfo(r)
			if id == "" && name == "" {
				return fail(http.StatusUnauthorized, "未登录")
			}
			l := a.findLink(id, name)
			if l == nil {
				return fail(http.StatusBadRequest, "还没有链接 WeTrakr 账号")
			}
			go a.syncAsync(h, l.UserID, syncFull)
			return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
		},
		"GET /api/wetrakr/status":               func(h *sdk.Host, r *sdk.Request) *sdk.Response { return adminOnly(a.handleAdminStatus)(h, r) },
		"POST /api/wetrakr/admin/connect/start": func(h *sdk.Host, r *sdk.Request) *sdk.Response { return adminOnly(a.handleAdminConnectStart)(h, r) },
		"POST /api/wetrakr/admin/connect/poll":  func(h *sdk.Host, r *sdk.Request) *sdk.Response { return adminOnly(a.handleAdminConnectPoll)(h, r) },
		"POST /api/wetrakr/admin/connect/cancel": func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			return adminOnly(func(h *sdk.Host, r *sdk.Request) *sdk.Response { return a.handleAdminCancel(r) })(h, r)
		},
		"POST /api/wetrakr/admin/disconnect": func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			return adminOnly(func(h *sdk.Host, r *sdk.Request) *sdk.Response { return a.handleAdminDisconnect(r) })(h, r)
		},
		"POST /api/wetrakr/admin/sync": func(h *sdk.Host, r *sdk.Request) *sdk.Response { return adminOnly(a.handleAdminSync)(h, r) },
		"POST /api/wetrakr/admin/reset": func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			return adminOnly(func(h *sdk.Host, r *sdk.Request) *sdk.Response { return a.handleAdminReset(r) })(h, r)
		},
		"GET /api/wetrakr/admin/diagnose": func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			return adminOnly(a.handleAdminDiagnose)(h, r)
		},
	}
}

func fail(status int, msg string) *sdk.Response {
	return sdk.JSON(status, map[string]any{"ok": false, "error": msg})
}

// adminOnly 在宿主 auth=admin 之外再校验一次，防御路由配置被改错。
func adminOnly(fn sdk.HandlerFunc) sdk.HandlerFunc {
	return func(h *sdk.Host, r *sdk.Request) *sdk.Response {
		if r != nil && r.User != nil && !r.User.IsAdmin && !r.User.IsAPIKey {
			return fail(http.StatusForbidden, "需要管理员")
		}
		return fn(h, r)
	}
}

type idBody struct {
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
}

func parseIDBody(r *sdk.Request) idBody {
	var b idBody
	if r != nil && len(r.Body) > 0 {
		_ = json.Unmarshal(r.Body, &b)
	}
	b.UserID = strings.TrimSpace(b.UserID)
	b.UserName = strings.TrimSpace(b.UserName)
	return b
}

// statusFor 返回某个用户的链接状态（不暴露 token）。
func (a *application) statusFor(id, name string) map[string]any {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.findLinkLocked(id, name)
	out := map[string]any{"linked": false}
	key := id
	if l != nil {
		key = l.UserID
		out = map[string]any{
			"linked":          strings.TrimSpace(l.Token) != "",
			"invalid":         l.Invalid,
			"userId":          l.UserID,
			"userName":        l.UserName,
			"internalId":      l.InternalID,
			"externalId":      l.ExternalID,
			"wetrakrUsername": l.WeTrakrUsername,
			"linkedAt":        timeLocalText(l.LinkedAt),
			"lastScrobbleAt":  timeText(l.LastScrobbleAt),
			"lastSyncAt":      timeText(l.LastSyncAt),
			"lastSyncResult":  l.LastSyncResult,
		}
	}
	if p := a.pending[key]; p != nil && now.Before(p.ExpiresAt) && p.UserCode != "" {
		out["pendingCode"] = p.UserCode
		out["pendingUrl"] = p.VerificationURL
	}
	if c := a.clocks[key]; c != nil && !c.NextCheck.IsZero() {
		out["nextCheckAt"] = timeLocalText(c.NextCheck)
	}
	return out
}

func timeLocalText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func (a *application) handlePage(h *sdk.Host, r *sdk.Request) *sdk.Response {
	page := a.pageHTML
	if page == "" {
		page = fallbackPage
	}
	return sdk.Bytes(http.StatusOK, "text/html; charset=utf-8", []byte(page))
}

func (a *application) handleMe(h *sdk.Host, r *sdk.Request) *sdk.Response {
	id, name, admin := a.userInfo(r)
	if id == "" && name == "" {
		return fail(http.StatusUnauthorized, "未登录")
	}
	if r.User != nil && r.User.ID != "" && r.User.Name != "" {
		a.rememberUser(r.User.ID, r.User.Name)
		if l := a.findLink(r.User.ID, r.User.Name); l != nil {
			a.attachInternalID(l.UserID, r.User.ID)
		}
	}
	st := a.statusFor(id, name)
	return sdk.JSON(http.StatusOK, map[string]any{
		"ok":            true,
		"version":       h.Version(),
		"admin":         admin,
		"apiConfigured": newEmbyClient(h.Config()) != nil,
		"link":          st,
	})
}

func (a *application) handleSelfConnectStart(h *sdk.Host, r *sdk.Request) *sdk.Response {
	if r.User == nil || (r.User.ID == "" && r.User.Name == "") {
		return fail(http.StatusUnauthorized, "未登录")
	}
	res, err := a.startConnect(h, a.selfKey(r), r.User.Name, r.User.ID)
	if err != nil {
		return fail(http.StatusBadGateway, err.Error())
	}
	return sdk.JSON(http.StatusOK, res)
}

func (a *application) handleSelfConnectPoll(h *sdk.Host, r *sdk.Request) *sdk.Response {
	if r.User == nil || (r.User.ID == "" && r.User.Name == "") {
		return fail(http.StatusUnauthorized, "未登录")
	}
	res, err := a.pollConnect(h, a.selfKey(r), r.User.Name)
	if err != nil {
		return fail(http.StatusBadGateway, err.Error())
	}
	return sdk.JSON(http.StatusOK, res)
}

func (a *application) handleAdminConnectStart(h *sdk.Host, r *sdk.Request) *sdk.Response {
	b := parseIDBody(r)
	if b.UserID == "" {
		return fail(http.StatusBadRequest, "缺少用户 ID")
	}
	if b.UserName == "" {
		if emby := newEmbyClient(h.Config()); emby != nil {
			ctx, cancel := contextWithTimeout(a.ctx, 15*time.Second)
			if u, err := pickUserMust(ctx, emby, b.UserID); err == nil && u != nil {
				b.UserName = u.Name
			}
			cancel()
		}
	}
	res, err := a.startConnect(h, b.UserID, b.UserName, "")
	if err != nil {
		return fail(http.StatusBadGateway, err.Error())
	}
	return sdk.JSON(http.StatusOK, res)
}

func pickUserMust(ctx context.Context, emby *embyClient, userID string) (*embyUser, error) {
	users, err := emby.listUsers(ctx)
	if err != nil {
		return nil, err
	}
	return pickUser(users, userID, "")
}

func (a *application) handleAdminConnectPoll(h *sdk.Host, r *sdk.Request) *sdk.Response {
	b := parseIDBody(r)
	if b.UserID == "" {
		return fail(http.StatusBadRequest, "缺少用户 ID")
	}
	res, err := a.pollConnect(h, b.UserID, b.UserName)
	if err != nil {
		return fail(http.StatusBadGateway, err.Error())
	}
	return sdk.JSON(http.StatusOK, res)
}

func (a *application) handleAdminCancel(r *sdk.Request) *sdk.Response {
	b := parseIDBody(r)
	if b.UserID != "" {
		a.cancelConnect(b.UserID)
	}
	return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (a *application) handleAdminDisconnect(r *sdk.Request) *sdk.Response {
	b := parseIDBody(r)
	if b.UserID == "" {
		return fail(http.StatusBadRequest, "缺少用户 ID")
	}
	id := b.UserID
	if l := a.findLink(b.UserID, b.UserName); l != nil {
		id = l.UserID
	}
	a.disconnect(id)
	return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (a *application) handleAdminSync(h *sdk.Host, r *sdk.Request) *sdk.Response {
	b := parseIDBody(r)
	if b.UserID != "" {
		l := a.findLink(b.UserID, b.UserName)
		if l == nil {
			return fail(http.StatusBadRequest, "这个用户还没有链接 WeTrakr 账号")
		}
		go a.syncAsync(h, l.UserID, syncFull)
		return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
	}
	go a.syncAllAsync(h, syncFull)
	return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (a *application) syncAllAsync(h *sdk.Host, mode syncMode) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		for _, l := range a.snapshotLinks() {
			if l == nil || l.Invalid || strings.TrimSpace(l.Token) == "" {
				continue
			}
			res, err := a.syncUser(h, l.UserID, mode, a.ctx)
			a.logSyncResult(h, l.UserID, l.UserName, res, err)
			a.updateClockAfter(l.UserID, res, err)
		}
	}()
}

func (a *application) handleAdminReset(r *sdk.Request) *sdk.Response {
	b := parseIDBody(r)
	if b.UserID == "" {
		return fail(http.StatusBadRequest, "缺少用户 ID")
	}
	id := b.UserID
	if l := a.findLink(b.UserID, b.UserName); l != nil {
		id = l.UserID
	}
	a.resetState(id)
	a.resetClock(id)
	return sdk.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (a *application) handleAdminStatus(h *sdk.Host, r *sdk.Request) *sdk.Response {
	cfg := h.Config()
	emby := newEmbyClient(cfg)
	users := []map[string]any{}
	seen := map[string]bool{}
	embyError := ""
	if emby != nil {
		ctx, cancel := contextWithTimeout(a.ctx, 20*time.Second)
		list, err := emby.listUsers(ctx)
		cancel()
		if err != nil {
			embyError = err.Error()
		} else {
			for _, u := range list {
				st := a.statusFor(u.ID, u.Name)
				st["id"] = u.ID
				st["name"] = u.Name
				st["admin"] = u.Policy.IsAdministrator
				users = append(users, st)
				seen[strings.ToLower(strings.TrimSpace(u.Name))] = true
			}
		}
	}
	// 没有 API 或 API 里找不到的已链接用户（按链接补上）。
	for _, l := range a.snapshotLinks() {
		if l == nil {
			continue
		}
		if seen[strings.ToLower(strings.TrimSpace(l.UserName))] {
			continue
		}
		st := a.statusFor(l.UserID, l.UserName)
		st["id"] = l.UserID
		st["name"] = l.UserName
		users = append(users, st)
		seen[strings.ToLower(strings.TrimSpace(l.UserName))] = true
	}

	libraries := []map[string]any{}
	if emby != nil {
		ctx, cancel := contextWithTimeout(a.ctx, 20*time.Second)
		libs, err := emby.listLibraries(ctx)
		cancel()
		if err != nil {
			if embyError == "" {
				embyError = err.Error()
			}
		} else {
			filter := a.exclusionFor(a.ctx, cfg)
			for _, lib := range libs {
				ex := filter.excluded("", lib.ItemID) || filter.excluded("", lib.ID) || filter.excluded("", lib.GUID)
				// 名称匹配在 exclusionFor 里已转成 ID/路径；这里再按名称判断一次。
				for _, e := range splitList(cfgString(cfg, "excludedLibraries", "")) {
					if strings.EqualFold(strings.TrimSpace(e), strings.TrimSpace(lib.Name)) {
						ex = true
					}
				}
				libraries = append(libraries, map[string]any{
					"id":             lib.ItemID,
					"name":           lib.Name,
					"collectionType": lib.CollectionType,
					"excluded":       ex,
				})
			}
		}
	}

	return sdk.JSON(http.StatusOK, map[string]any{
		"ok":            true,
		"version":       h.Version(),
		"apiConfigured": emby != nil,
		"embyError":     embyError,
		"users":         users,
		"libraries":     libraries,
		"settings": map[string]any{
			"scrobblePlaying":    cfgBool(cfg, "scrobblePlaying", true),
			"syncToWeTrakr":      cfgBool(cfg, "syncToWeTrakr", true),
			"syncFromWeTrakr":    cfgBool(cfg, "syncFromWeTrakr", true),
			"checkIntervalMin":   cfgInt(cfg, "checkIntervalMinutes", 30),
			"maxCheckIntervalHr": cfgInt(cfg, "maxCheckIntervalHours", 6),
		},
	})
}

// contextWithTimeout 以插件生命周期为父 context。
func contextWithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, d)
}

var _ = fmt.Sprintf
var _ = errors.New

// handleAdminDiagnose 只读检查：列出某链接在 WeTrakr 侧能看到的数据量，便于确认上传是否落库。
func (a *application) handleAdminDiagnose(h *sdk.Host, r *sdk.Request) *sdk.Response {
	raw := strings.TrimSpace(r.Query.Get("userId"))
	l := a.findLink(raw, "")
	if l == nil && raw != "" {
		l = a.findLink("", raw)
	}
	if l == nil {
		return fail(http.StatusNotFound, "没有这个用户的 WeTrakr 链接，请传 userId")
	}
	cfg := h.Config()
	client := a.wtClient(cfg)
	server := h.Server()
	sctx := &syncContext{Token: l.Token, UserID: l.UserID, UserName: l.UserName,
		ServerID: server.ID, ServerName: server.Name, ServerVersion: server.Version}
	ctx, cancel := contextWithTimeout(a.ctx, 45*time.Second)
	defer cancel()
	status, err := client.getStatus(ctx, sctx)
	if err != nil {
		return fail(http.StatusBadGateway, "读取 WeTrakr 状态失败："+err.Error())
	}
	counts := map[string]int{}
	samples := map[string][]map[string]any{}
	for _, section := range snapshotSections {
		cursor := ""
		for pageN := 0; pageN < 200; pageN++ {
			page, err := client.getSnapshot(ctx, sctx, section, cursor)
			if err != nil {
				return fail(http.StatusBadGateway, "读取 WeTrakr 快照失败（"+section+"）："+err.Error())
			}
			counts[section] += len(page.Titles)
			for _, row := range page.Titles {
				if len(samples[section]) >= 3 {
					break
				}
				samples[section] = append(samples[section], map[string]any{
					"type": row.Type, "ids": row.Ids, "season": row.Season, "episode": row.Episode,
					"watched": row.Watched, "favorite": row.Favorite, "rating": row.Rating,
				})
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
	}
	username := ""
	var settings any
	maxBatch := 0
	if status != nil {
		username = status.Username
		maxBatch = status.MaxBatch
		if status.Settings != nil {
			settings = status.Settings.Sync
		}
	}
	return sdk.JSON(http.StatusOK, map[string]any{
		"ok": true, "userId": l.UserID, "userName": l.UserName,
		"internalId": l.InternalID, "externalId": l.ExternalID, "wetrakrUsername": username,
		"maxBatch": maxBatch, "settings": settings,
		"counts": counts, "samples": samples,
	})
}
