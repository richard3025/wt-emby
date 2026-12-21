package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

type playbackInfo struct {
	eventName    string
	userID       string
	userName     string
	itemID       string
	itemName     string
	itemType     string
	sessionID    string
	positionTick int64
	runtimeTicks int64
	paused       bool
	completed    bool
}

func objectValue(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func textValue(v any) string {
	switch v := v.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	}
	return ""
}

func intValue(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		n, _ := x.Int64()
		return n
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	}
	return 0
}

func pickValue(m map[string]any, names ...string) any {
	for _, n := range names {
		if v, ok := m[n]; ok {
			return v
		}
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func decodePlaybackEvent(raw []byte) (*playbackInfo, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	session := objectValue(root["Session"])
	if session == nil {
		return nil, errors.New("播放事件缺少 Session 结构")
	}
	info := &playbackInfo{}
	info.sessionID = textValue(pickValue(session, "PlaySessionID", "PlaySessionId", "SessionID", "SessionId", "ID", "Id", "DeviceId"))
	info.userID = textValue(pickValue(session, "UserID", "UserId"))
	info.userName = textValue(session["UserName"])
	info.itemID = firstNonEmpty(
		textValue(pickValue(root, "ItemID", "ItemId")),
		textValue(pickValue(session, "ItemID", "ItemId")),
	)
	info.itemName = textValue(root["ItemName"])
	info.itemType = textValue(root["ItemType"])
	info.positionTick = intValue(session["PositionTicks"])
	info.runtimeTicks = intValue(session["RuntimeTicks"])
	if info.runtimeTicks == 0 {
		info.runtimeTicks = intValue(root["RuntimeTicks"])
	}
	info.paused, _ = session["IsPaused"].(bool)
	completed, _ := root["PlayedToCompletion"].(bool)
	if !completed {
		completed, _ = session["PlayedToCompletion"].(bool)
	}
	info.completed = completed
	if info.sessionID == "" && (info.itemID == "" || (info.userID == "" && info.userName == "")) {
		return nil, errors.New("播放事件缺少可关联的会话标识")
	}
	return info, nil
}

// ───── 暂停/继续由 IsPaused 的变化推导 ─────

func (a *application) seedPaused(sessionKey string, paused bool) {
	if sessionKey == "" {
		return
	}
	a.pauseMu.Lock()
	defer a.pauseMu.Unlock()
	a.paused[sessionKey] = paused
}

func (a *application) pauseTransition(sessionKey string, paused bool) string {
	if sessionKey == "" {
		return ""
	}
	a.pauseMu.Lock()
	defer a.pauseMu.Unlock()
	was, had := a.paused[sessionKey]
	a.paused[sessionKey] = paused
	if !had {
		if paused {
			return "PlaybackPause"
		}
		return ""
	}
	if was == paused {
		return ""
	}
	if paused {
		return "PlaybackPause"
	}
	return "PlaybackUnpause"
}

func (a *application) clearPause(sessionKey string) {
	if sessionKey == "" {
		return
	}
	a.pauseMu.Lock()
	defer a.pauseMu.Unlock()
	delete(a.paused, sessionKey)
}

// ───── 事件入口 ─────

func (a *application) event(h *sdk.Host, ev sdk.Event) {
	switch ev.Name {
	case "user.deleted":
		a.handleUserDeleted(h, ev)
	case "playback.started", "playback.paused", "playback.stopped":
		a.handlePlayback(h, ev)
	}
}

func (a *application) handleUserDeleted(h *sdk.Host, ev sdk.Event) {
	dec := json.NewDecoder(bytes.NewReader(ev.Data))
	dec.UseNumber()
	var root map[string]any
	if dec.Decode(&root) != nil {
		return
	}
	id := textValue(pickValue(root, "UserID", "UserId"))
	name := textValue(pickValue(root, "UserName", "userName"))
	if id == "" && name == "" {
		return
	}
	a.mu.Lock()
	target := id
	if l := a.findLinkLocked(id, name); l != nil {
		target = l.UserID
	}
	a.removeLinkLocked(target)
	delete(a.clocks, target)
	a.mu.Unlock()
	if target != "" {
		a.resetState(target)
	}
	a.removePending(target)
	a.saveLinks()
	h.Info("WeTrakr：用户已删除，链接已移除", "user", target)
}

func (a *application) handlePlayback(h *sdk.Host, ev sdk.Event) {
	cfg := h.Config()
	if !cfgBool(cfg, "scrobblePlaying", true) {
		if ev.Name == "playback.stopped" {
			if info, err := decodePlaybackEvent(ev.Data); err == nil {
				a.markPlaying(info.itemID, false)
				a.clearPause(info.sessionID)
			}
		}
		return
	}
	info, err := decodePlaybackEvent(ev.Data)
	if err != nil {
		h.Debug("WeTrakr：无法解析播放事件", "event", ev.Name, "error", err.Error())
		return
	}

	eventName := ""
	switch ev.Name {
	case "playback.started":
		a.seedPaused(info.sessionID, info.paused)
		a.markPlaying(info.itemID, true)
		eventName = "PlaybackStart"
	case "playback.paused":
		eventName = a.pauseTransition(info.sessionID, info.paused)
		a.markPlaying(info.itemID, !info.paused)
	case "playback.stopped":
		a.clearPause(info.sessionID)
		a.markPlaying(info.itemID, false)
		eventName = "PlaybackStop"
	}
	if eventName == "" {
		return
	}
	l := a.findLink(info.userID, info.userName)
	if l == nil || l.Invalid || l.Token == "" {
		return
	}
	a.noteActive(l.UserID)
	if eventName == "PlaybackStart" {
		a.pendingSyncSoon(l.UserID)
	}
	if info.itemID == "" {
		return
	}
	item, err := a.itemInfo(h, info.itemID)
	if err != nil || item == nil {
		h.Debug("WeTrakr：读取条目失败，跳过上报", "item", info.itemID, "error", errString(err))
		return
	}
	if item.Type != "Movie" && item.Type != "Episode" {
		return
	}
	if filter := a.exclusionFor(a.ctx, cfg); filter != nil && filter.excluded(item.Path, item.LibraryID) {
		return
	}
	paused := info.paused
	if eventName == "PlaybackStop" || eventName == "PlaybackUnpause" {
		paused = false
	}
	payload := &scrobblePayload{
		Event:         eventName,
		UserID:        l.UserID,
		UserName:      l.UserName,
		IsOwner:       true,
		ItemID:        item.ID,
		ItemType:      item.Type,
		Name:          item.Name,
		ProviderIDs:   providerIDsFromProviders(item.ProviderIDs),
		PositionTicks: info.positionTick,
		RuntimeTicks:  item.RuntimeTicks,
		IsPaused:      paused,
		Played:        eventName == "PlaybackStop" && info.completed,
	}
	if info.runtimeTicks > 0 {
		payload.RuntimeTicks = info.runtimeTicks
	}
	if item.Type == "Episode" {
		payload.Season = item.SeasonNumber
		payload.Episode = item.EpisodeNumber
		payload.SeriesName = item.SeriesName
		if item.SeriesID != "" {
			if series, err := a.itemInfo(h, item.SeriesID); err == nil && series != nil {
				payload.SeriesProviderIDs = &providerIDs{}
				sp := providerIDsFromProviders(series.ProviderIDs)
				payload.SeriesProviderIDs = &sp
				if series.Name != "" {
					payload.SeriesName = series.Name
				}
			}
		}
		if payload.SeriesProviderIDs == nil {
			empty := providerIDs{}
			payload.SeriesProviderIDs = &empty
		}
	}
	a.sendScrobbleAsync(h, l.UserID, l.Token, payload)
}

func (a *application) itemInfo(h *sdk.Host, itemID string) (*sdk.Item, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	it, err := h.Item(ctx, itemID)
	if err != nil {
		if errors.Is(err, sdk.ErrNotFound) {
			return nil, sdk.ErrNotFound
		}
		return nil, err
	}
	return it, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (a *application) sendScrobbleAsync(h *sdk.Host, userID, token string, p *scrobblePayload) {
	go func() {
		client := a.wtClient(h.Config())
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			err := client.sendScrobble(ctx, token, p)
			cancel()
			if err == nil {
				now := time.Now()
				a.mu.Lock()
				if l := a.findLinkLocked(userID, ""); l != nil {
					l.LastScrobbleAt = &now
				}
				a.mu.Unlock()
				a.saveLinks()
				if p.Played {
					a.markLivePlayed(userID, p.ItemID)
				}
				return
			}
			lastErr = err
			var ae *apiError
			if errors.As(err, &ae) && ae.Status < 500 {
				h.Warn("WeTrakr 拒绝了播放上报", "event", p.Event, "status", ae.Status, "error", err.Error())
				return
			}
			if attempt == 0 {
				time.Sleep(2 * time.Second)
			}
		}
		h.Warn("WeTrakr 播放上报失败", "event", p.Event, "item", p.Name, "error", errString(lastErr))
	}()
}

// ───── 供同步使用的说明 ─────

func (a *application) describeScrobbleLink(l *link) string {
	if l == nil {
		return "未链接"
	}
	if l.WeTrakrUsername != "" {
		return "已链接到 WeTrakr 账号 " + l.WeTrakrUsername
	}
	return fmt.Sprintf("已链接（%s）", l.UserID)
}
