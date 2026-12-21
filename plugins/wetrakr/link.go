package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

// ───── 设备码链接（WeTrakr 账号 ↔ NovaEmby 用户） ─────

func (a *application) pendingFor(userID string) *pendingLink {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.pending[userID]
	if p != nil && time.Now().After(p.ExpiresAt) {
		delete(a.pending, userID)
		return nil
	}
	return p
}

func (a *application) removePending(userID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.pending, userID)
}

func (a *application) startConnect(h *sdk.Host, userID, userName, internalID string) (map[string]any, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, errors.New("缺少用户 ID")
	}
	ctx, cancel := contextWithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	client := a.wtClient(h.Config())
	code, err := client.requestDeviceCode(ctx)
	if err != nil {
		return nil, err
	}
	if code.DeviceCode == "" {
		return nil, errors.New("WeTrakr 没有返回设备码")
	}
	expires := code.ExpiresIn
	if expires <= 0 {
		expires = 600
	}
	interval := code.Interval
	if interval < 2 {
		interval = 5
	}
	verify := code.VerificationURL
	if verify == "" {
		verify = "https://wetrakr.com/activate?platform=emby"
	}
	a.mu.Lock()
	a.pending[userID] = &pendingLink{
		DeviceCode:      code.DeviceCode,
		UserCode:        code.UserCode,
		VerificationURL: verify,
		ExpiresAt:       time.Now().Add(time.Duration(expires) * time.Second),
		Interval:        interval,
		UserName:        userName,
		InternalID:      internalID,
	}
	a.mu.Unlock()
	return map[string]any{
		"ok":              true,
		"userCode":        code.UserCode,
		"verificationUrl": verify,
		"interval":        interval,
		"expiresIn":       expires,
	}, nil
}

func (a *application) pollConnect(h *sdk.Host, userID, userName string) (map[string]any, error) {
	userID = strings.TrimSpace(userID)
	p := a.pendingFor(userID)
	if p == nil {
		return map[string]any{"status": "none"}, nil
	}
	if p.UserName != "" && userName == "" {
		userName = p.UserName
	}
	ctx, cancel := contextWithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	tok, err := a.wtClient(h.Config()).pollDeviceToken(ctx, p.DeviceCode)
	if err != nil {
		code := apiErrorCode(err)
		switch code {
		case "expired_token":
			a.removePending(userID)
			return map[string]any{"status": "expired"}, nil
		case "access_denied":
			a.removePending(userID)
			return map[string]any{"status": "denied", "error": "用户拒绝了授权"}, nil
		}
		a.removePending(userID)
		return map[string]any{"status": "denied", "error": err.Error()}, nil
	}
	if tok == nil || tok.AccessToken == "" {
		return map[string]any{"status": "pending"}, nil
	}
	a.removePending(userID)

	a.mu.Lock()
	internalID := p.InternalID
	oldName := p.UserName
	if internalID == "" {
		internalID = a.internalIDForNameLocked(userName)
	}
	if userName == "" {
		userName = oldName
	}
	nl := &link{
		UserID:          userID,
		UserName:        userName,
		InternalID:      internalID,
		Token:           tok.AccessToken,
		WeTrakrUsername: tok.Username,
		LinkedAt:        time.Now(),
	}
	if internalID != "" && userName != "" {
		if a.userNames == nil {
			a.userNames = map[string]string{}
		}
		a.userNames[internalID] = userName
	}
	// 同一个 WeTrakr 账号只会保留一个绑定（新绑定会让旧 token 失效）。
	var stale []string
	for _, l := range a.links {
		if l == nil || l.UserID == userID {
			continue
		}
		if tok.Username != "" && strings.EqualFold(l.WeTrakrUsername, tok.Username) {
			stale = append(stale, l.UserName)
		}
	}
	a.upsertLinkLocked(nl)
	a.mu.Unlock()

	a.saveLinks()
	a.saveUsers()
	a.resetState(userID)
	a.resetClock(userID)
	go a.syncAsync(h, userID, syncFull)
	return map[string]any{"status": "linked", "username": tok.Username, "staleLinksRemoved": stale}, nil
}

func (a *application) cancelConnect(userID string) {
	a.removePending(userID)
}

func (a *application) disconnect(userID string) {
	a.removePending(userID)
	a.mu.Lock()
	a.removeLinkLocked(userID)
	a.mu.Unlock()
	a.resetState(userID)
	a.resetClock(userID)
	a.saveLinks()
}

func (a *application) removeLinkLocked(id string) {
	id = strings.TrimSpace(id)
	out := a.links[:0]
	for _, l := range a.links {
		if l != nil && l.UserID != id {
			out = append(out, l)
		}
	}
	a.links = out
}

func (a *application) linkStatus(l *link) map[string]any {
	if l == nil {
		return map[string]any{"linked": false}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]any{
		"linked":          strings.TrimSpace(l.Token) != "",
		"invalid":         l.Invalid,
		"userId":          l.UserID,
		"userName":        l.UserName,
		"wetrakrUsername": l.WeTrakrUsername,
		"linkedAt":        timeText(&l.LinkedAt),
		"lastScrobbleAt":  timeText(l.LastScrobbleAt),
		"lastSyncAt":      timeText(l.LastSyncAt),
		"lastSyncResult":  l.LastSyncResult,
	}
	if p := a.pending[l.UserID]; p != nil && time.Now().Before(p.ExpiresAt) {
		out["pendingCode"] = p.UserCode
		out["pendingUrl"] = p.VerificationURL
	}
	return out
}

func timeText(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func (a *application) logSyncResult(h *sdk.Host, userID, name string, res syncResult, err error) {
	switch {
	case err != nil:
		h.Warn("WeTrakr 同步失败", "user", name, "error", err.Error())
	case res.busy:
		h.Debug("WeTrakr 已有同步在运行", "user", name)
	default:
		h.Info("WeTrakr 同步完成", "user", name, "uploaded", res.uploaded, "applied", res.applied, "progress", res.progress, "unchanged", res.unchanged)
	}
}

// ───── 供页面使用的小工具 ─────

func (a *application) userLabel(h *sdk.Host, userID, userName string) string {
	if strings.TrimSpace(userName) != "" {
		return userName
	}
	if l := a.findLink(userID, ""); l != nil && l.UserName != "" {
		return l.UserName
	}
	return userID
}

func (a *application) summaryString(userID string) string {
	if l := a.findLink(userID, ""); l != nil {
		if l.Invalid {
			return "WeTrakr 已拒绝这个链接，请重新链接"
		}
		if l.LastSyncResult != "" {
			return l.LastSyncResult
		}
	}
	return ""
}

func (a *application) selfID(r *sdk.Request) string {
	if r == nil || r.User == nil {
		return ""
	}
	return r.User.ID
}

// selfKey 返回链接记录实际使用的主键：管理员可能是用对外的 Emby 用户 ID 链接的。
func (a *application) selfKey(r *sdk.Request) string {
	if r == nil || r.User == nil {
		return ""
	}
	if l := a.findLink(r.User.ID, r.User.Name); l != nil {
		return l.UserID
	}
	return r.User.ID
}

func (a *application) userInfo(r *sdk.Request) (string, string, bool) {
	if r == nil || r.User == nil {
		return "", "", false
	}
	return r.User.ID, r.User.Name, r.User.IsAdmin
}

func invalidLinkError(l *link) error {
	if l == nil {
		return errors.New("这个用户还没有链接 WeTrakr 账号")
	}
	if l.Invalid {
		return fmt.Errorf("WeTrakr 已拒绝 %s 的链接，请在插件页面重新链接", l.UserName)
	}
	return nil
}
