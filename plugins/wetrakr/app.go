package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

type link struct {
	UserID          string     `json:"userId"`
	UserName        string     `json:"userName"`
	ExternalID      string     `json:"externalId,omitempty"` // Emby 兼容 API 对外 User.Id
	InternalID      string     `json:"internalId,omitempty"` // NovaEmby 账号主键（事件里的 UserID）
	Token           string     `json:"token"`
	WeTrakrUsername string     `json:"wetrakrUsername,omitempty"`
	LinkedAt        time.Time  `json:"linkedAt"`
	Invalid         bool       `json:"invalid,omitempty"`
	LastScrobbleAt  *time.Time `json:"lastScrobbleAt,omitempty"`
	LastSyncAt      *time.Time `json:"lastSyncAt,omitempty"`
	LastSyncResult  string     `json:"lastSyncResult,omitempty"`
}

type linksFile struct {
	Links []*link `json:"links"`
}

type pendingLink struct {
	DeviceCode      string
	UserCode        string
	VerificationURL string
	ExpiresAt       time.Time
	Interval        int
	UserName        string
	InternalID      string // 自己链接时已知的 NovaEmby 账号主键
}

type userClock struct {
	LastCheck   time.Time
	NextCheck   time.Time
	Interval    time.Duration
	ActiveUntil time.Time
}

type application struct {
	h      *sdk.Host
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	links     []*link
	pending   map[string]*pendingLink
	clocks    map[string]*userClock
	userNames map[string]string // NovaEmby 账号主键 → 用户名（来自 user.* / playback.* 事件）

	syncMu    sync.Mutex
	pauseMu   sync.Mutex
	paused    map[string]bool
	liveMu    sync.Mutex
	liveSent  map[string]time.Time
	playingMu sync.Mutex
	playing   map[string]bool

	exclMu    sync.Mutex
	exclCache *libraryFilter
	exclAt    time.Time

	pageHTML string
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

func cfgString(c sdk.Config, key, def string) string {
	if _, ok := c[key]; !ok {
		return def
	}
	v := strings.TrimSpace(c.String(key))
	if v == "" {
		return def
	}
	return v
}

func cfgBool(c sdk.Config, key string, def bool) bool {
	if v, ok := c[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return def
}

func cfgInt(c sdk.Config, key string, def int) int {
	if _, ok := c[key]; !ok {
		return def
	}
	return int(c.Int(key))
}

func (a *application) init(h *sdk.Host) error {
	a.h = h
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.pending = map[string]*pendingLink{}
	a.clocks = map[string]*userClock{}
	a.userNames = map[string]string{}
	a.liveSent = map[string]time.Time{}
	a.playing = map[string]bool{}
	a.paused = map[string]bool{}
	if err := os.MkdirAll(h.DataDir(), 0o755); err != nil {
		return err
	}
	a.loadLinks()
	a.loadUsers()
	if page, err := readPageAsset(); err == nil {
		a.pageHTML = page
	} else {
		a.pageHTML = fallbackPage
	}
	h.Info("WeTrakr 插件已启动", "links", len(a.links), "version", h.Version())
	a.wg.Add(1)
	go a.schedulerLoop()
	return nil
}

func (a *application) configure(h *sdk.Host, cfg sdk.Config) error {
	// 配置变化后清空排除媒体库缓存，按新配置重新计算。
	a.exclMu.Lock()
	a.exclCache = nil
	a.exclAt = time.Time{}
	a.exclMu.Unlock()
	h.Info("WeTrakr 配置已更新", "syncTo", cfgBool(cfg, "syncToWeTrakr", true), "syncFrom", cfgBool(cfg, "syncFromWeTrakr", true))
	return nil
}

func (a *application) shutdown(h *sdk.Host) {
	if a.cancel != nil {
		a.cancel()
	}
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(1800 * time.Millisecond):
	}
	a.saveLinks()
	a.saveUsers()
}

// ───── 链接持久化 ─────

func (a *application) linksPath() string { return filepath.Join(a.h.DataDir(), "links.json") }

func (a *application) loadLinks() {
	b, err := os.ReadFile(a.linksPath())
	if err != nil {
		return
	}
	var f linksFile
	if err := jsonUnmarshal(b, &f); err != nil {
		a.h.Warn("WeTrakr links.json 无法解析，已忽略", "error", err.Error())
		return
	}
	a.links = f.Links
}

func (a *application) saveLinks() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.saveLinksLocked()
}

func (a *application) saveLinksLocked() {
	if a.h == nil {
		return
	}
	b, err := jsonMarshal(linksFile{Links: a.links})
	if err != nil {
		return
	}
	path := a.linksPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func (l *link) matchesID(id string) bool {
	id = strings.TrimSpace(id)
	if l == nil || id == "" {
		return false
	}
	return strings.EqualFold(l.UserID, id) ||
		(l.InternalID != "" && strings.EqualFold(l.InternalID, id)) ||
		(l.ExternalID != "" && strings.EqualFold(l.ExternalID, id))
}

func (a *application) findLinkLocked(id, name string) *link {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	for _, l := range a.links {
		if l != nil && l.matchesID(id) {
			return l
		}
	}
	if name != "" {
		for _, l := range a.links {
			if strings.EqualFold(strings.TrimSpace(l.UserName), name) {
				return l
			}
		}
	}
	return nil
}

func (a *application) findLink(id, name string) *link {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.findLinkLocked(id, name)
}

func (a *application) snapshotLinks() []*link {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*link, 0, len(a.links))
	for _, l := range a.links {
		if l != nil {
			cp := *l
			out = append(out, &cp)
		}
	}
	return out
}

func (a *application) upsertLinkLocked(nl *link) {
	out := a.links[:0]
	for _, l := range a.links {
		if l == nil {
			continue
		}
		sameID := nl.UserID != "" && l.UserID == nl.UserID
		sameName := nl.UserName != "" && strings.EqualFold(strings.TrimSpace(l.UserName), strings.TrimSpace(nl.UserName))
		sameWT := nl.WeTrakrUsername != "" && strings.EqualFold(l.WeTrakrUsername, nl.WeTrakrUsername)
		if sameID || sameName || sameWT {
			continue
		}
		out = append(out, l)
	}
	a.links = append(out, nl)
}

func (a *application) removeLinkByID(id string) {
	id = strings.TrimSpace(id)
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.links[:0]
	for _, l := range a.links {
		if l != nil && l.UserID != id {
			out = append(out, l)
		}
	}
	a.links = out
}

func (a *application) markLinkInvalid(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.findLinkLocked(id, ""); l != nil {
		l.Invalid = true
	}
}

// ───── 用户目录（账号主键 → 用户名） ─────

type userNamesFile struct {
	Users map[string]string `json:"users"`
}

func (a *application) usersPath() string { return filepath.Join(a.h.DataDir(), "users.json") }

func (a *application) loadUsers() {
	b, err := os.ReadFile(a.usersPath())
	if err != nil {
		return
	}
	var f userNamesFile
	if err := jsonUnmarshal(b, &f); err != nil {
		return
	}
	if f.Users != nil {
		a.userNames = f.Users
	}
}

func (a *application) saveUsers() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.saveUsersLocked()
}

func (a *application) saveUsersLocked() {
	if a.h == nil {
		return
	}
	if a.userNames == nil {
		return
	}
	b, err := jsonMarshal(userNamesFile{Users: a.userNames})
	if err != nil {
		return
	}
	path := a.usersPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

// internalIDForNameLocked 按用户名查账号主键；重名时不猜。
func (a *application) internalIDForNameLocked(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	found := ""
	for id, n := range a.userNames {
		if strings.EqualFold(strings.TrimSpace(n), name) {
			if found != "" && found != id {
				return ""
			}
			found = id
		}
	}
	return found
}

// rememberUser 记下事件里出现的「账号主键 → 用户名」，供管理员链接与改名时匹配。
func (a *application) rememberUser(id, name string) {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" || name == "" {
		return
	}
	a.mu.Lock()
	if a.userNames == nil {
		a.userNames = map[string]string{}
	}
	changed := a.userNames[id] != name
	a.userNames[id] = name
	if changed {
		a.saveUsersLocked()
	}
	a.mu.Unlock()
}

// attachInternalID 把事件里的账号主键补到链接上（管理员用对外 ID 链接的用户会用到）。
func (a *application) attachInternalID(linkID, internalID string) {
	linkID = strings.TrimSpace(linkID)
	internalID = strings.TrimSpace(internalID)
	if linkID == "" || internalID == "" {
		return
	}
	a.mu.Lock()
	l := a.findLinkLocked(linkID, "")
	changed := false
	if l != nil && l.InternalID != internalID {
		l.InternalID = internalID
		changed = true
	}
	if changed {
		a.saveLinksLocked()
	}
	a.mu.Unlock()
}

// attachExternalID 缓存宿主对外 User.Id，减少之后按用户名的查找。
func (a *application) attachExternalID(linkID, externalID string) {
	linkID = strings.TrimSpace(linkID)
	externalID = strings.TrimSpace(externalID)
	if linkID == "" || externalID == "" {
		return
	}
	a.mu.Lock()
	l := a.findLinkLocked(linkID, "")
	changed := false
	if l != nil && l.ExternalID != externalID {
		l.ExternalID = externalID
		changed = true
	}
	if changed {
		a.saveLinksLocked()
	}
	a.mu.Unlock()
}

// ───── 每用户同步状态文件 ─────

func (a *application) statePath(userID string) string {
	return filepath.Join(a.h.DataDir(), "state-"+hex.EncodeToString([]byte(userID))+".json")
}

func (a *application) loadState(userID string) *userState {
	b, err := os.ReadFile(a.statePath(userID))
	if err != nil {
		return newUserState()
	}
	st := newUserState()
	if err := jsonUnmarshal(b, st); err != nil {
		a.h.Warn("WeTrakr 同步状态损坏，已从零开始", "user", userID, "error", err.Error())
		return newUserState()
	}
	if st.Items == nil {
		st.Items = map[string]*itemState{}
	}
	return st
}

func (a *application) saveState(userID string, st *userState) {
	if st == nil {
		return
	}
	st.Version = 1
	b, err := jsonMarshal(st)
	if err != nil {
		return
	}
	path := a.statePath(userID)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		a.h.Warn("WeTrakr 同步状态保存失败", "user", userID, "error", err.Error())
		return
	}
	_ = os.Rename(tmp, path)
}

func (a *application) resetState(userID string) {
	if a.h == nil {
		return
	}
	_ = os.Remove(a.statePath(userID))
}

// ───── 播放中条目（避免写续播点时覆盖正在播放的条目） ─────

func (a *application) markPlaying(itemID string, playing bool) {
	if itemID == "" {
		return
	}
	a.playingMu.Lock()
	defer a.playingMu.Unlock()
	if playing {
		a.playing[itemID] = true
	} else {
		delete(a.playing, itemID)
	}
}

func (a *application) isPlaying(itemID string) bool {
	a.playingMu.Lock()
	defer a.playingMu.Unlock()
	return a.playing[itemID]
}

// ───── 实时上报去重（同一条目 24 小时内已由实时事件上报过“看完”） ─────

func liveKey(userID, itemID string) string { return userID + "\x00" + itemID }

func (a *application) markLivePlayed(userID, itemID string) {
	a.liveMu.Lock()
	defer a.liveMu.Unlock()
	a.liveSent[liveKey(userID, itemID)] = time.Now()
	if len(a.liveSent) > 20000 {
		cutoff := time.Now().Add(-24 * time.Hour)
		for k, v := range a.liveSent {
			if v.Before(cutoff) {
				delete(a.liveSent, k)
			}
		}
	}
}

func (a *application) livePlayedSince(userID, itemID string, since time.Time) bool {
	a.liveMu.Lock()
	defer a.liveMu.Unlock()
	at, ok := a.liveSent[liveKey(userID, itemID)]
	if !ok {
		return false
	}
	if time.Since(at) > 24*time.Hour {
		return false
	}
	return !at.Before(since)
}

func (a *application) wtClient(cfg sdk.Config) *wtClient {
	return newWTClient(cfgString(cfg, "apiBaseUrl", "https://api.wetrakr.com"), a.h.Version())
}

// errNoEmbyConfig 表示没有配置 NovaEmby 地址 / API Key，双向同步不可用。
var errNoEmbyConfig = errors.New("未配置 NovaEmby 地址或 API Key，无法进行双向同步")

func errBusy() error { return errors.New("另一个同步正在运行，请稍后再试") }
