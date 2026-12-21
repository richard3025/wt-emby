package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

// ───── 每个用户的同步状态 ─────

type itemState struct {
	Played              bool       `json:"played,omitempty"`
	LastPlayed          *time.Time `json:"lastPlayed,omitempty"`
	PlayCount           int        `json:"playCount,omitempty"`
	Favorite            bool       `json:"favorite,omitempty"`
	Rating              *float64   `json:"rating,omitempty"`
	Position            int64      `json:"position,omitempty"`
	PositionFromWeTrakr bool       `json:"positionFromWeTrakr,omitempty"`
	UnwatchedInEmby     bool       `json:"unwatchedInEmby,omitempty"`
}

type userState struct {
	Version      int                   `json:"version"`
	InitialDone  bool                  `json:"initialDone"`
	SnapshotDone bool                  `json:"snapshotDone"`
	CursorSince  *time.Time            `json:"cursorSince,omitempty"`
	LastScanAt   *time.Time            `json:"lastScanAt,omitempty"`
	Items        map[string]*itemState `json:"items"`
	Settings     *syncSettings         `json:"settings,omitempty"`
	MaxBatch     int                   `json:"maxBatch,omitempty"`
}

func newUserState() *userState {
	return &userState{
		Version:  1,
		Items:    map[string]*itemState{},
		MaxBatch: 1000,
	}
}

func (s *userState) get(id string) *itemState {
	st := s.Items[id]
	if st == nil {
		st = &itemState{}
		s.Items[id] = st
	}
	return st
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}

func defaultSyncSettings() *syncSettings {
	return &syncSettings{
		ImportWatched: true, ImportProgress: true, ImportRatings: true, ImportFavorites: true,
		PushWatched: true, PushProgress: true, PushRatings: true, PushFavorites: true, PushPlanning: true,
	}
}

func rememberItem(st *itemState, ud embyUserData) {
	if st.Played && !ud.Played {
		st.UnwatchedInEmby = true
	}
	if ud.Played {
		st.UnwatchedInEmby = false
	}
	st.Played = ud.Played
	st.LastPlayed = cloneTime(ud.LastPlayedDate)
	st.PlayCount = ud.PlayCount
	st.Favorite = ud.IsFavorite
	st.Rating = cloneFloat(ud.Rating)
	if st.Position != ud.PlaybackPositionTicks {
		st.PositionFromWeTrakr = false
	}
	st.Position = ud.PlaybackPositionTicks
}

// ───── 一次同步的结果 ─────

type syncMode int

const (
	syncCheck syncMode = iota
	syncFull
)

func (m syncMode) String() string {
	if m == syncFull {
		return "full"
	}
	return "check"
}

type syncResult struct {
	uploaded  int
	applied   int
	progress  int
	unchanged bool
	busy      bool
}

func (r syncResult) changed() bool { return r.uploaded > 0 || r.applied > 0 || r.progress > 0 }

func (r syncResult) text() string {
	if r.busy {
		return "已有同步在运行"
	}
	if r.unchanged && !r.changed() {
		return "没有变化"
	}
	return fmt.Sprintf("上传 %d 条到 WeTrakr，写回 %d 条到 NovaEmby，%d 个续播点", r.uploaded, r.applied, r.progress)
}

func (a *application) syncAsync(h *sdk.Host, userID string, mode syncMode) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		res, err := a.syncUser(h, userID, mode, a.ctx)
		l := a.findLink(userID, "")
		name := userID
		if l != nil {
			name = l.UserName
		}
		a.logSyncResult(h, userID, name, res, err)
		a.updateClockAfter(userID, res, err)
	}()
}

// syncUser 同步一个已链接用户。调用方拿不到 syncMu 时返回 busy。
func (a *application) syncUser(h *sdk.Host, userID string, mode syncMode, parent context.Context) (syncResult, error) {
	var res syncResult
	if !a.syncMu.TryLock() {
		res.busy = true
		return res, nil
	}
	defer a.syncMu.Unlock()

	cfg := h.Config()
	toWT := cfgBool(cfg, "syncToWeTrakr", true)
	fromWT := cfgBool(cfg, "syncFromWeTrakr", true)
	if !toWT && !fromWT {
		return res, errors.New("两个同步方向都关闭了")
	}
	emby := newEmbyClient(cfg)
	if emby == nil {
		return res, errNoEmbyConfig
	}
	l := a.findLink(userID, "")
	if l == nil {
		return res, errors.New("这个用户还没有链接 WeTrakr 账号")
	}
	if strings.TrimSpace(l.Token) == "" {
		return res, errors.New("链接缺少 WeTrakr 令牌，请重新链接")
	}
	if l.Invalid {
		return res, errors.New("WeTrakr 已拒绝这个链接，请重新链接")
	}

	if parent == nil {
		parent = a.ctx
	}
	timeout := 3 * time.Minute
	if mode == syncFull {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	state := a.loadState(l.UserID)
	defer a.saveState(l.UserID, state)

	server := h.Server()
	sctx := &syncContext{
		Token:         l.Token,
		UserID:        l.UserID,
		UserName:      l.UserName,
		ServerID:      server.ID,
		ServerName:    server.Name,
		ServerVersion: server.Version,
	}
	client := a.wtClient(cfg)

	if state.Settings == nil {
		status, err := client.getStatus(ctx, sctx)
		if err != nil {
			return res, a.handleSyncError(l, err)
		}
		if status.Settings != nil && status.Settings.Sync != nil {
			state.Settings = status.Settings.Sync
		} else {
			state.Settings = defaultSyncSettings()
		}
		if status.MaxBatch > 0 {
			state.MaxBatch = status.MaxBatch
		}
	}

	user, err := emby.resolveUser(ctx, l)
	if err != nil {
		return res, err
	}
	// 记下宿主对外 User.Id，后续按 ID 查找，用户名变化也不影响同步。
	a.attachExternalID(l.UserID, user.ID)

	writeLink := func(result syncResult) {
		now := time.Now()
		a.mu.Lock()
		cur := a.findLinkLocked(l.UserID, "")
		if cur != nil {
			cur.LastSyncAt = &now
			cur.LastSyncResult = result.text()
			if cur.UserName == "" {
				cur.UserName = user.Name
			}
		}
		a.mu.Unlock()
		a.saveLinks()
	}

	var uploadErr error
	if toWT {
		uploaded, err := a.upload(ctx, h, client, sctx, emby, l, user, state)
		if err != nil {
			uploadErr = a.handleSyncError(l, err)
		} else {
			res.uploaded = uploaded
		}
	}
	if uploadErr != nil {
		return res, uploadErr
	}

	if fromWT {
		applied, unchanged, progress, err := a.pull(ctx, h, client, sctx, emby, l, user, state, mode == syncFull)
		if err != nil {
			return res, a.handleSyncError(l, err)
		}
		res.applied = applied
		res.unchanged = unchanged
		res.progress = progress
		h.Info("WeTrakr 拉取结果", "user", user.Name, "applied", applied, "unchanged", unchanged, "progress", progress)
	}

	writeLink(res)
	return res, nil
}

func (a *application) handleSyncError(l *link, err error) error {
	var ae *apiError
	if errors.As(err, &ae) {
		if ae.Status == http.StatusUnauthorized {
			a.markLinkInvalid(l.UserID)
			a.saveLinks()
			return errors.New("WeTrakr 已拒绝这个链接（401），请在插件页面重新链接")
		}
		if ae.Code == "account_excluded" {
			return errors.New("这个 NovaEmby 账号在 WeTrakr 的「Settings → Emby」里被停用了")
		}
	}
	return err
}

// ───── 上传：NovaEmby → WeTrakr ─────

type pendingUpload struct {
	item   embyItem
	ud     embyUserData
	ids    extIDs
	series *extIDs
	typ    string
}

// importType 把 Emby 类型转成 WeTrakr 的类型名。
func importType(t string) string {
	switch t {
	case "Movie":
		return "movie"
	case "Series":
		return "show"
	case "Episode":
		return "episode"
	}
	return ""
}

func (a *application) upload(ctx context.Context, h *sdk.Host, client *wtClient, sctx *syncContext, emby *embyClient, l *link, user *embyUser, state *userState) (int, error) {
	// 以前扫描失败时可能留下 InitialDone=true 但一个条目都没有的状态；
	// 这种情况按首次导入重新来一次。
	initial := !state.InitialDone || len(state.Items) == 0
	items, err := emby.interestingItems(ctx, user.ID)
	if err != nil {
		return 0, err
	}
	filter := a.exclusionFor(ctx, h.Config())

	// 剧集的 series 外部 ID 手册。
	var seriesByID map[string]embyItem
	for _, it := range items {
		if it.Type == "Episode" && it.SeriesID != "" {
			if seriesByID == nil {
				seriesByID = map[string]embyItem{}
				if all, err := emby.series(ctx, user.ID); err == nil {
					for _, s := range all {
						seriesByID[s.ID] = s
					}
				} else {
					h.Debug("WeTrakr：读取剧集列表失败，剧集将无法附带剧集级 ID", "error", err.Error())
				}
			}
			break
		}
	}

	type candidate struct {
		item embyItem
		ud   embyUserData
	}
	var payloads []map[string]any
	var allRemembered []candidate

	for _, it := range items {
		if it.ID == "" {
			continue
		}
		if filter != nil && filter.excluded(it.Path, it.LibraryID) {
			continue
		}
		typ := importType(it.Type)
		if typ == "" {
			continue
		}
		ud := it.userData()
		ids := extIDsFromProviders(it.ProviderIDs)
		var seriesIDs *extIDs
		if typ == "episode" {
			empty := extIDs{}
			seriesIDs = &empty
			if s, ok := seriesByID[it.SeriesID]; ok {
				x := extIDsFromProviders(s.ProviderIDs)
				seriesIDs = &x
				if it.SeriesName == "" {
					it.SeriesName = s.Name
				}
			}
		}
		if ids.empty() && (seriesIDs == nil || seriesIDs.empty()) {
			continue
		}
		allRemembered = append(allRemembered, candidate{item: it, ud: ud})

		var (
			payload map[string]any
			changed bool
		)
		if initial {
			interesting := ud.Played || ud.IsFavorite || ud.Rating != nil || ud.PlaybackPositionTicks > 0
			if !interesting {
				continue
			}
			payload, changed = buildImportPayload(it, ud, ids, seriesIDs, typ, false)
			if changed {
				fav := ud.IsFavorite
				payload["is_favorite"] = fav
				if ud.Rating != nil {
					payload["rating"] = *ud.Rating
				}
			}
		} else {
			st := state.Items[it.ID]
			if st == nil {
				st = &itemState{}
			}
			payload, changed = a.diffImportPayload(l.UserID, it, ud, ids, seriesIDs, typ, st)
		}
		if !changed || payload == nil {
			continue
		}
		payloads = append(payloads, payload)
	}
	h.Info("WeTrakr 上传扫描", "user", user.Name, "initial", initial, "scanned", len(items), "queued", len(payloads))

	if len(payloads) == 0 {
		if initial {
			for _, c := range allRemembered {
				rememberItem(state.get(c.item.ID), c.ud)
			}
			// 即使没有可上传的条目，也要把已知状态记下来，之后的增量才不会误报。
			state.InitialDone = true
			now := time.Now()
			state.LastScanAt = &now
		}
		return 0, nil
	}

	maxBatch := state.MaxBatch
	if maxBatch <= 0 {
		maxBatch = 1000
	}
	if maxBatch > 1000 {
		maxBatch = 1000
	}
	mode := "incremental"
	if initial {
		mode = "initial"
	}
	if err := a.sendImportBatches(ctx, client, sctx, payloads, mode, maxBatch, state); err != nil {
		return 0, err
	}
	if initial {
		for _, c := range allRemembered {
			rememberItem(state.get(c.item.ID), c.ud)
		}
		state.InitialDone = true
	} else {
		for _, c := range allRemembered {
			rememberItem(state.get(c.item.ID), c.ud)
		}
	}
	now := time.Now()
	state.LastScanAt = &now
	return len(payloads), nil
}

// buildImportPayload 组装一条 import 条目（不含 is_favorite / rating 的可选字段）。
func buildImportPayload(it embyItem, ud embyUserData, ids extIDs, seriesIDs *extIDs, typ string, newPlay bool) (map[string]any, bool) {
	p := map[string]any{
		"type":           typ,
		"ids":            ids,
		"title":          it.Name,
		"played":         ud.Played,
		"new_play":       newPlay,
		"play_count":     ud.PlayCount,
		"position_ticks": ud.PlaybackPositionTicks,
		"runtime_ticks":  int64(0),
	}
	if it.RunTimeTicks != nil {
		p["runtime_ticks"] = *it.RunTimeTicks
	}
	if typ == "episode" {
		if seriesIDs != nil {
			p["series_ids"] = *seriesIDs
		}
		if it.ParentIndexNumber != nil {
			p["season"] = *it.ParentIndexNumber
		}
		if it.IndexNumber != nil {
			p["episode"] = *it.IndexNumber
		}
		if it.SeriesName != "" {
			p["series_title"] = it.SeriesName
		}
	} else if it.ProductionYear > 0 {
		p["year"] = it.ProductionYear
	}
	if ud.LastPlayedDate != nil && !ud.LastPlayedDate.IsZero() {
		p["last_played_at"] = ud.LastPlayedDate.UTC().Format(time.RFC3339Nano)
	}
	if typ != "episode" {
		if ids.empty() {
			return nil, false
		}
	}
	if typ == "episode" && ids.empty() && (seriesIDs == nil || seriesIDs.empty()) {
		return nil, false
	}
	return p, true
}

// diffImportPayload 与上次同步的状态比较，只返回有变化的条目。
func (a *application) diffImportPayload(userID string, it embyItem, ud embyUserData, ids extIDs, seriesIDs *extIDs, typ string, st *itemState) (map[string]any, bool) {
	newPlay := false
	changed := false
	var lastPlayed time.Time
	if st.LastPlayed != nil {
		lastPlayed = *st.LastPlayed
	}
	if ud.Played && typ != "show" {
		replay := st.Played && ud.LastPlayedDate != nil && (st.LastPlayed == nil || ud.LastPlayedDate.After(st.LastPlayed.Add(time.Minute)))
		if !st.Played || replay {
			if !a.livePlayedSince(userID, it.ID, lastPlayed) {
				newPlay = true
				changed = true
			}
		}
	}
	favChanged := ud.IsFavorite != st.Favorite
	if favChanged {
		changed = true
	}
	ratingChanged := !sameRating(ud.Rating, st.Rating)
	if ratingChanged {
		changed = true
	}
	if !ud.Played && typ != "show" && ud.PlaybackPositionTicks > 0 && ud.PlaybackPositionTicks != st.Position {
		changed = true
	}
	if !changed {
		return nil, false
	}
	payload, ok := buildImportPayload(it, ud, ids, seriesIDs, typ, newPlay)
	if !ok {
		return nil, false
	}
	if favChanged {
		payload["is_favorite"] = ud.IsFavorite
	}
	if ratingChanged {
		if ud.Rating == nil {
			payload["rating"] = nil
		} else {
			payload["rating"] = *ud.Rating
		}
	}
	return payload, true
}

func (a *application) sendImportBatches(ctx context.Context, client *wtClient, sctx *syncContext, payloads []map[string]any, mode string, maxBatch int, state *userState) error {
	if maxBatch < 1 {
		maxBatch = 1
	}
	sessionID := randomHex(16)
	batches := [][]map[string]any{}
	for i := 0; i < len(payloads); i += maxBatch {
		end := i + maxBatch
		if end > len(payloads) {
			end = len(payloads)
		}
		batches = append(batches, payloads[i:end])
	}
	server := serverInfoPayload{ID: sctx.ServerID, Name: sctx.ServerName}
	for i, b := range batches {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		batch := &importBatch{
			SessionID: sessionID,
			Mode:      mode,
			Final:     i == len(batches)-1,
			Server:    server,
			Items:     b,
		}
		accepted, err := client.postImport(ctx, sctx, batch)
		if err != nil {
			return err
		}
		if err := waitImportBatch(ctx, client, sctx, accepted); err != nil {
			return err
		}
	}
	return nil
}

func waitImportBatch(ctx context.Context, client *wtClient, sctx *syncContext, accepted *importAccepted) error {
	if accepted == nil {
		return errors.New("WeTrakr 没有返回导入结果")
	}
	if accepted.Status == "failed" || accepted.Status == "canceled" {
		return fmt.Errorf("WeTrakr 导入失败：%s", firstNonEmpty(accepted.Error, accepted.Status))
	}
	if accepted.BatchesDone >= accepted.Batch {
		return nil
	}
	deadline := time.Now().Add(15 * time.Minute)
	delay := time.Second
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if delay < 5*time.Second {
			delay *= 2
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
		}
		job, err := client.getImportJob(ctx, sctx, accepted.JobID)
		if err != nil {
			continue
		}
		if job == nil {
			continue
		}
		if job.Status == "failed" || job.Status == "canceled" {
			return fmt.Errorf("WeTrakr 导入失败：%s", firstNonEmpty(job.Error, job.Status))
		}
		if job.BatchesDone >= accepted.Batch {
			return nil
		}
	}
	return errors.New("WeTrakr 导入超时")
}

// ───── 下载：WeTrakr → NovaEmby ─────

var snapshotSections = []string{"tracks", "ratings", "favorites"}

type pullOutcome struct {
	applied   int
	unchanged bool
	progress  int
}

func (a *application) pull(ctx context.Context, h *sdk.Host, client *wtClient, sctx *syncContext, emby *embyClient, l *link, user *embyUser, state *userState, full bool) (int, bool, int, error) {
	out := pullOutcome{}
	index := &libraryIndex{emby: emby, userID: user.ID}
	filter := a.exclusionFor(ctx, h.Config())

	getSettings := func() *syncSettings {
		if state.Settings != nil {
			return state.Settings
		}
		return defaultSyncSettings()
	}

	for pass := 0; pass < 2; pass++ {
		if !state.SnapshotDone || state.CursorSince == nil {
			var cursorSince *time.Time
			for _, section := range snapshotSections {
				cursor := ""
				for pageN := 0; pageN < 200; pageN++ {
					select {
					case <-ctx.Done():
						return out.applied, out.unchanged, out.progress, ctx.Err()
					default:
					}
					page, err := client.getSnapshot(ctx, sctx, section, cursor)
					if err != nil {
						return out.applied, out.unchanged, out.progress, err
					}
					if cursorSince == nil && page.CursorSince != nil {
						cursorSince = page.CursorSince
					}
					for _, row := range page.Titles {
						out.applied += a.applyRow(ctx, h, emby, user.ID, state, index, filter, getSettings(), &row, false)
					}
					if page.NextCursor == "" {
						break
					}
					cursor = page.NextCursor
				}
			}
			if cursorSince == nil {
				now := time.Now()
				cursorSince = &now
			}
			state.CursorSince = cursorSince
			state.SnapshotDone = true
			full = true
		}

		var inProgress []inProgressRow
		hasChanges := false
		var pullErr error
		for guard := 0; guard < 100; guard++ {
			select {
			case <-ctx.Done():
				return out.applied, out.unchanged, out.progress, ctx.Err()
			default:
			}
			changes, err := client.getChanges(ctx, sctx, *state.CursorSince, full)
			if err != nil {
				if apiErrorCode(err) == "SNAPSHOT_REQUIRED" {
					state.SnapshotDone = false
					state.CursorSince = nil
					full = true
					pullErr = err
					break
				}
				return out.applied, out.unchanged, out.progress, err
			}
			if changes.Settings != nil && changes.Settings.Sync != nil {
				state.Settings = changes.Settings.Sync
			}
			if changes.MaxBatch != nil && *changes.MaxBatch > 0 {
				state.MaxBatch = *changes.MaxBatch
			}
			if changes.Unchanged {
				ns := changes.NextSince
				state.CursorSince = &ns
				if !hasChanges {
					out.unchanged = true
				}
				out.applied += a.applyProgress(ctx, emby, user.ID, state, index, filter, getSettings(), inProgress, hasChanges)
				return out.applied, out.unchanged, out.progress, nil
			}
			hasChanges = true
			for _, row := range changes.Titles {
				out.applied += a.applyRow(ctx, h, emby, user.ID, state, index, filter, getSettings(), &row, true)
			}
			ns := changes.NextSince
			state.CursorSince = &ns
			inProgress = changes.InProgress
			full = true
			if !changes.HasMore {
				break
			}
		}
		if pullErr != nil {
			if apiErrorCode(pullErr) == "SNAPSHOT_REQUIRED" && pass == 0 {
				continue
			}
			return out.applied, out.unchanged, out.progress, pullErr
		}
		if hasChanges {
			out.progress = a.applyProgress(ctx, emby, user.ID, state, index, filter, getSettings(), inProgress, true)
		}
		return out.applied, out.unchanged, out.progress, nil
	}
	return out.applied, out.unchanged, out.progress, errors.New("WeTrakr 同步状态重置失败")
}

// keepLocalUnwatch 判断 Emby 里主动取消的已看是否应压过 WeTrakr 的已看状态。
func keepLocalUnwatch(st *itemState, watched *watchedState) bool {
	if !st.UnwatchedInEmby {
		return false
	}
	if watched == nil {
		return false
	}
	if watched.Unknown || watched.LastWatchedAt == nil {
		return true
	}
	if st.LastPlayed == nil {
		return true
	}
	return !watched.LastWatchedAt.After(*st.LastPlayed)
}

func (a *application) applyRow(ctx context.Context, h *sdk.Host, emby *embyClient, userID string, state *userState, index *libraryIndex, filter *libraryFilter, sync *syncSettings, row *titleRow, fromChanges bool) int {
	items, err := index.find(ctx, row)
	if err != nil {
		h.Debug("WeTrakr：查找本地条目失败", "type", row.Type, "error", err.Error())
	}
	if len(items) == 0 {
		h.Debug("WeTrakr：WeTrakr 的条目在本机找不到对应媒体",
			"type", row.Type, "tmdb", idText(row.Ids), "season", ptrText(row.Season), "episode", ptrText(row.Episode))
		return 0
	}
	applied := 0
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		if filter != nil && filter.excluded(item.Path, item.LibraryID) {
			continue
		}
		ud := item.userData()
		st := state.get(item.ID)
		dirty := false
		unwatchFromWT := false

		if st.Played && !ud.Played {
			st.UnwatchedInEmby = true
		}

		if sync.PushWatched && row.Watched != nil && item.Type != "Series" {
			if row.Watched.IsWatched && !ud.Played && !keepLocalUnwatch(st, row.Watched) {
				ud.Played = true
				if ud.PlayCount < 1 {
					ud.PlayCount = 1
				}
				if row.Watched.PlayCount > ud.PlayCount {
					ud.PlayCount = row.Watched.PlayCount
				}
				if !row.Watched.Unknown && row.Watched.LastWatchedAt != nil {
					ud.LastPlayedDate = row.Watched.LastWatchedAt
				} else if ud.LastPlayedDate == nil {
					now := time.Now()
					ud.LastPlayedDate = &now
				}
				ud.PlaybackPositionTicks = 0
				dirty = true
			} else if fromChanges && row.ExplicitUnwatch && ud.Played {
				unchangedLocally := st.Played && (ud.LastPlayedDate == nil || st.LastPlayed == nil || !ud.LastPlayedDate.After(*st.LastPlayed))
				if unchangedLocally {
					ud.Played = false
					dirty = true
					unwatchFromWT = true
				}
			}
		}

		if sync.PushFavorites && ud.IsFavorite != row.Favorite {
			if row.Favorite || (fromChanges && st.Favorite && ud.IsFavorite) {
				ud.IsFavorite = row.Favorite
				dirty = true
			}
		}

		if sync.PushRatings {
			if row.Rating != nil && (ud.Rating == nil || !sameRating(ud.Rating, row.Rating)) && (ud.Rating == nil || absFloat(*ud.Rating-*row.Rating) >= 0.5) {
				ud.Rating = row.Rating
				dirty = true
			} else if fromChanges && row.Rating == nil && ud.Rating != nil && sameRating(st.Rating, ud.Rating) {
				ud.Rating = nil
				dirty = true
			}
		}

		if dirty {
			before := item.userData()
			if err := emby.saveUserData(ctx, userID, item.ID, ud); err != nil {
				if ferr := emby.saveUserDataFallback(ctx, userID, item.ID, before, ud); ferr != nil {
					h.Warn("WeTrakr：写回观看状态失败", "item", item.Name, "error", err.Error())
					continue
				}
			}
			applied++
			rememberItem(st, ud)
			if unwatchFromWT {
				st.UnwatchedInEmby = false
			}
			item.UserData = &ud
		} else {
			rememberItem(st, ud)
		}
	}
	return applied
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func (a *application) applyProgress(ctx context.Context, emby *embyClient, userID string, state *userState, index *libraryIndex, filter *libraryFilter, sync *syncSettings, rows []inProgressRow, hasChanges bool) int {
	if !sync.PushProgress || !hasChanges {
		return 0
	}
	written := 0
	wanted := map[string]bool{}
	for _, row := range rows {
		items, _ := index.find(ctx, &titleRow{Type: row.Type, Ids: row.Ids, SeriesIds: row.SeriesIds, Season: row.Season, Episode: row.Episode})
		for _, item := range items {
			if item.ID == "" {
				continue
			}
			if filter != nil && filter.excluded(item.Path, item.LibraryID) {
				continue
			}
			wanted[item.ID] = true
			if a.isPlaying(item.ID) {
				continue
			}
			ud := item.userData()
			st := state.get(item.ID)
			var ticks int64
			if row.PositionMs != nil && *row.PositionMs > 0 {
				ticks = *row.PositionMs * 10000
			} else if item.RunTimeTicks != nil && *item.RunTimeTicks > 0 {
				ticks = int64(float64(*item.RunTimeTicks) * row.Percent / 100.0)
			}
			if ticks <= 0 {
				continue
			}
			ours := st.PositionFromWeTrakr && ud.PlaybackPositionTicks == st.Position
			if ud.PlaybackPositionTicks > 0 && !ours {
				continue
			}
			if diff := ud.PlaybackPositionTicks - ticks; diff < 300000000 && diff > -300000000 {
				continue
			}
			ud.PlaybackPositionTicks = ticks
			if ud.LastPlayedDate == nil && row.UpdatedAt != nil {
				ud.LastPlayedDate = row.UpdatedAt
			}
			if err := emby.saveUserData(ctx, userID, item.ID, ud); err != nil {
				continue
			}
			before := st.Position
			rememberItem(st, ud)
			st.Position = ticks
			st.PositionFromWeTrakr = true
			if before == ticks {
				st.PositionFromWeTrakr = true
			}
			written++
			item.UserData = &ud
		}
	}
	// 清理此前由同步写入、但 WeTrakr 已经不再续播的点。
	var stale []string
	for id, st := range state.Items {
		if st != nil && st.PositionFromWeTrakr && !wanted[id] && !a.isPlaying(id) {
			stale = append(stale, id)
		}
	}
	for _, id := range stale {
		item, err := emby.getItem(ctx, userID, id)
		if err != nil || item == nil {
			continue
		}
		if filter != nil && filter.excluded(item.Path, item.LibraryID) {
			continue
		}
		ud := item.userData()
		st := state.get(id)
		if ud.PlaybackPositionTicks == st.Position {
			ud.PlaybackPositionTicks = 0
			if err := emby.saveUserData(ctx, userID, id, ud); err == nil {
				rememberItem(st, ud)
			}
		}
		st.PositionFromWeTrakr = false
	}
	return written
}

// ───── 外部 ID → 本地条目索引 ─────

type libraryIndex struct {
	emby     *embyClient
	userID   string
	loaded   bool
	movies   map[string][]embyItem
	series   map[string][]embyItem
	episodes map[string][]embyItem // seriesId → episodes（按需加载）
	byMovie  bool
}

func addIndexItem(m map[string][]embyItem, ids extIDs, it embyItem) {
	add := func(key string) {
		if key == "" {
			return
		}
		for _, x := range m[key] {
			if x.ID == it.ID {
				return
			}
		}
		m[key] = append(m[key], it)
	}
	if ids.Tmdb != nil {
		add("tmdb:" + strconv.FormatInt(*ids.Tmdb, 10))
	}
	if ids.Imdb != "" {
		add("imdb:" + strings.ToLower(ids.Imdb))
	}
	if ids.Tvdb != nil {
		add("tvdb:" + strconv.FormatInt(*ids.Tvdb, 10))
	}
}

func lookupIndexed(m map[string][]embyItem, ids extIDs) []embyItem {
	if ids.Tmdb != nil {
		if v := m["tmdb:"+strconv.FormatInt(*ids.Tmdb, 10)]; len(v) > 0 {
			return v
		}
	}
	if ids.Imdb != "" {
		if v := m["imdb:"+strings.ToLower(ids.Imdb)]; len(v) > 0 {
			return v
		}
	}
	if ids.Tvdb != nil {
		if v := m["tvdb:"+strconv.FormatInt(*ids.Tvdb, 10)]; len(v) > 0 {
			return v
		}
	}
	return nil
}

func (idx *libraryIndex) load(ctx context.Context) error {
	if idx.loaded {
		return nil
	}
	idx.loaded = true
	idx.movies = map[string][]embyItem{}
	idx.series = map[string][]embyItem{}
	idx.episodes = map[string][]embyItem{}
	movies, err := idx.emby.movies(ctx, idx.userID)
	if err != nil {
		return err
	}
	for _, m := range movies {
		addIndexItem(idx.movies, extIDsFromProviders(m.ProviderIDs), m)
	}
	shows, err := idx.emby.series(ctx, idx.userID)
	if err != nil {
		return err
	}
	for _, s := range shows {
		addIndexItem(idx.series, extIDsFromProviders(s.ProviderIDs), s)
	}
	return nil
}

func (idx *libraryIndex) episodesOf(ctx context.Context, seriesID string) ([]embyItem, error) {
	if idx.episodes == nil {
		idx.episodes = map[string][]embyItem{}
	}
	if eps, ok := idx.episodes[seriesID]; ok {
		return eps, nil
	}
	eps, err := idx.emby.episodesOf(ctx, idx.userID, seriesID)
	if err != nil {
		return nil, err
	}
	idx.episodes[seriesID] = eps
	return eps, nil
}

func (idx *libraryIndex) find(ctx context.Context, row *titleRow) ([]embyItem, error) {
	if err := idx.load(ctx); err != nil {
		return nil, err
	}
	switch row.Type {
	case "movie":
		if v := lookupIndexed(idx.movies, row.Ids); len(v) > 0 {
			return v, nil
		}
		return idx.searchFallback(ctx, row.Ids, "Movie")
	case "show":
		if v := lookupIndexed(idx.series, row.Ids); len(v) > 0 {
			return v, nil
		}
		return idx.searchFallback(ctx, row.Ids, "Series")
	case "episode":
		var result []embyItem
		if row.Season != nil && row.Episode != nil {
			for _, s := range lookupIndexed(idx.series, row.SeriesIds) {
				eps, err := idx.episodesOf(ctx, s.ID)
				if err != nil {
					continue
				}
				for _, e := range eps {
					if e.ParentIndexNumber != nil && e.IndexNumber != nil &&
						*e.ParentIndexNumber == *row.Season && *e.IndexNumber == *row.Episode {
						result = append(result, e)
					}
				}
			}
		}
		if len(result) == 0 {
			fb, _ := idx.searchFallback(ctx, row.Ids, "Episode")
			result = append(result, fb...)
		}
		return result, nil
	}
	return nil, nil
}

func (idx *libraryIndex) searchFallback(ctx context.Context, ids extIDs, types string) ([]embyItem, error) {
	try := func(v string) ([]embyItem, error) {
		return idx.emby.findByProviderID(ctx, idx.userID, v, types)
	}
	if ids.Tmdb != nil {
		if items, err := try("tmdb." + strconv.FormatInt(*ids.Tmdb, 10)); err == nil && len(items) > 0 {
			return items, nil
		}
	}
	if ids.Imdb != "" {
		if items, err := try("imdb." + strings.ToLower(ids.Imdb)); err == nil && len(items) > 0 {
			return items, nil
		}
	}
	if ids.Tvdb != nil {
		if items, err := try("tvdb." + strconv.FormatInt(*ids.Tvdb, 10)); err == nil && len(items) > 0 {
			return items, nil
		}
	}
	return nil, nil
}

// ───── 定时任务与调度 ─────

func (a *application) taskSync(h *sdk.Host, t *sdk.Task) (string, error) {
	cfg := h.Config()
	if newEmbyClient(cfg) == nil {
		return "", errors.New("请先在插件设置里填写 NovaEmby 地址和 API Key")
	}
	links := a.snapshotLinks()
	if len(links) == 0 {
		return "", sdk.Skip("还没有链接 WeTrakr 账号")
	}
	var total syncResult
	okCount := 0
	var lastErr error
	for i, l := range links {
		select {
		case <-t.Context.Done():
			return "", t.Context.Err()
		default:
		}
		if l == nil || l.Invalid || l.Token == "" {
			continue
		}
		res, err := a.syncUser(h, l.UserID, syncFull, t.Context)
		a.logSyncResult(h, l.UserID, l.UserName, res, err)
		if err != nil {
			lastErr = err
		} else if res.busy {
			lastErr = errors.New("有另一个同步正在运行，请稍后再试")
		} else {
			okCount++
			total.uploaded += res.uploaded
			total.applied += res.applied
			total.progress += res.progress
		}
		t.Progress(100 * float64(i+1) / float64(len(links)))
	}
	if okCount == 0 {
		if lastErr != nil {
			return "", lastErr
		}
		return "", sdk.Skip("没有可同步的已链接账号（链接可能已失效或全部是测试账号）")
	}
	msg := fmt.Sprintf("已同步 %d 个账号：上传 %d 条，写回 %d 条，续播点 %d 个", okCount, total.uploaded, total.applied, total.progress)
	if lastErr != nil {
		msg += "；部分账号失败：" + lastErr.Error()
	}
	return msg, nil
}

func (a *application) schedulerLoop() {
	defer a.wg.Done()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-timer.C:
			a.schedulerTick()
			timer.Reset(time.Minute)
		}
	}
}

func (a *application) schedulerTick() {
	h := a.h
	if h == nil {
		return
	}
	cfg := h.Config()
	if !cfgBool(cfg, "syncToWeTrakr", true) && !cfgBool(cfg, "syncFromWeTrakr", true) {
		return
	}
	if newEmbyClient(cfg) == nil {
		return
	}
	links := a.snapshotLinks()
	now := time.Now()
	for _, l := range links {
		if l == nil || l.Invalid || l.Token == "" {
			continue
		}
		a.mu.Lock()
		c := a.clocks[l.UserID]
		if c == nil {
			c = &userClock{NextCheck: now.Add(time.Duration(20+rand.Intn(40)) * time.Second)}
			a.clocks[l.UserID] = c
		}
		due := c.NextCheck.IsZero() || !now.Before(c.NextCheck)
		a.mu.Unlock()
		if !due {
			continue
		}
		res, err := a.syncUser(h, l.UserID, syncCheck, a.ctx)
		if res.busy {
			a.mu.Lock()
			if c := a.clocks[l.UserID]; c != nil {
				c.NextCheck = now.Add(time.Minute)
			}
			a.mu.Unlock()
			continue
		}
		a.updateClockAfter(l.UserID, res, err)
	}
}

func (a *application) updateClockAfter(userID string, res syncResult, err error) {
	h := a.h
	if h == nil {
		return
	}
	cfg := h.Config()
	minInterval := time.Duration(cfgInt(cfg, "checkIntervalMinutes", 30)) * time.Minute
	if minInterval < time.Minute {
		minInterval = 30 * time.Minute
	}
	maxInterval := time.Duration(cfgInt(cfg, "maxCheckIntervalHours", 6)) * time.Hour
	if maxInterval < minInterval {
		maxInterval = minInterval
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.clocks[userID]
	if c == nil {
		c = &userClock{Interval: minInterval}
		a.clocks[userID] = c
	}
	next := c.Interval * 2
	if err != nil || !res.changed() {
		if next < minInterval {
			next = minInterval
		}
		if next > maxInterval {
			next = maxInterval
		}
	} else {
		next = minInterval
	}
	c.Interval = next
	c.LastCheck = now
	wait := next
	if c.ActiveUntil.After(now) && wait > 30*time.Minute {
		wait = 30 * time.Minute
	}
	c.NextCheck = now.Add(wait)
}

func (a *application) resetClock(userID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.clocks, userID)
}

// noteActive 记录用户刚开始/正在使用 Emby：尽快检查一次 WeTrakr 的变化。
func (a *application) noteActive(userID string) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.clocks[userID]
	if c == nil {
		c = &userClock{}
		a.clocks[userID] = c
	}
	c.ActiveUntil = now.Add(30 * time.Minute)
	if now.Sub(c.LastCheck) >= 10*time.Minute && (c.NextCheck.IsZero() || c.NextCheck.After(now.Add(20*time.Second))) {
		c.NextCheck = now.Add(20 * time.Second)
	}
}

func (a *application) pendingSyncSoon(userID string) { a.noteActive(userID) }

// 供 JSON 解析一些没有用到的类型（避免误报未使用）。
var _ = json.Number("")

func idText(ids extIDs) string {
	switch {
	case ids.Tmdb != nil:
		return "tmdb:" + strconv.FormatInt(*ids.Tmdb, 10)
	case ids.Imdb != "":
		return "imdb:" + ids.Imdb
	case ids.Tvdb != nil:
		return "tvdb:" + strconv.FormatInt(*ids.Tvdb, 10)
	}
	return ""
}

func ptrText(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}
