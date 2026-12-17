package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/headless_browser"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

const (
	feedModeFast = "fast"
	feedModeTop  = "top"
	feedModeCold = "cold"
)

// errWarmFeedRiskOrAuth 标记小红书页面跳转到登录页或安全验证页，不应自动重试或静默降级。
var errWarmFeedRiskOrAuth = errors.New("xiaohongshu login required or security verification triggered")

// warmFeedBlockedURLs 仅拦截图片、视频、字体等媒体资源，保留前端 JS 与 API 请求。
var warmFeedBlockedURLs = []string{
	"*sns-webpic*",
	"*sns-img*",
	"*sns-avatar*",
	"*sns-video*",
	"*.jpg*",
	"*.jpeg*",
	"*.png*",
	"*.webp*",
	"*.avif*",
	"*.gif*",
	"*.mp4*",
	"*.woff*",
}

// resolveFeedMode 归一化并校验首页刷新模式。
func resolveFeedMode(requested string, warmEnabled bool) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(requested))
	if mode == "" {
		if warmEnabled {
			return feedModeFast, nil
		}
		return feedModeCold, nil
	}
	switch mode {
	case feedModeFast, feedModeTop, feedModeCold:
		return mode, nil
	default:
		return "", fmt.Errorf("不支持的刷新模式 %q，可选值: fast | top | cold", requested)
	}
}

// warmFeedsRunner 维护一个常驻的防指纹浏览器首页标签页，
// 通过屏蔽媒体资源并直接触发页面原生 Pinia feedStore.fetchFeeds() 消除冷启动开销。
type warmFeedsRunner struct {
	mu      sync.Mutex
	browser *headless_browser.Browser
	page    *rod.Page
}

func newWarmFeedsRunner() *warmFeedsRunner {
	return &warmFeedsRunner{}
}

// WarmUp 主动启动并预热常驻浏览器页面（幂等）。
func (w *warmFeedsRunner) WarmUp(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ensureReadyLocked(ctx)
}

// Invalidate 在登录态变化（扫码成功或删 Cookie）后销毁常驻浏览器，下一次请求按新 Cookie 重建。
func (w *warmFeedsRunner) Invalidate() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closeLocked()
}

// Close 在服务退出时优雅关闭常驻浏览器。
func (w *warmFeedsRunner) Close() {
	w.Invalidate()
}

func (w *warmFeedsRunner) closeLocked() {
	if w.browser != nil {
		w.browser.Close()
		w.browser = nil
		w.page = nil
	}
}

type warmEvalPayload struct {
	OK    bool               `json:"ok"`
	Error string             `json:"error"`
	URL   string             `json:"url"`
	Feeds []xiaohongshu.Feed `json:"feeds"`
}

func parseWarmFeedsPayload(raw string) ([]xiaohongshu.Feed, error) {
	var payload warmEvalPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("解析常驻首页返回失败: %w", err)
	}
	if payload.Error == "RISK_OR_AUTH" {
		return nil, fmt.Errorf("%w (url=%s)", errWarmFeedRiskOrAuth, payload.URL)
	}
	if payload.Error != "" {
		return nil, fmt.Errorf("常驻首页执行失败: %s (url=%s)", payload.Error, payload.URL)
	}
	notes := make([]xiaohongshu.Feed, 0, len(payload.Feeds))
	for _, f := range payload.Feeds {
		if f.ModelType == "note" {
			notes = append(notes, f)
		}
	}
	return notes, nil
}

// ensureReadyLocked 懒加载启动并预热常驻 /explore 标签页。
func (w *warmFeedsRunner) ensureReadyLocked(ctx context.Context) (err error) {
	if w.browser != nil && w.page != nil {
		return nil
	}

	b := newBrowser()
	defer func() {
		if r := recover(); r != nil {
			b.Close()
			err = fmt.Errorf("初始化常驻浏览器发生异常: %v", r)
		} else if err != nil {
			b.Close()
		}
	}()

	page := b.NewPage()
	pp := page.Context(ctx).Timeout(45 * time.Second)

	if err = (proto.NetworkEnable{}).Call(pp); err != nil {
		return fmt.Errorf("启用 Network 域失败: %w", err)
	}
	if err = (proto.NetworkSetBlockedURLs{Urls: warmFeedBlockedURLs}).Call(pp); err != nil {
		logrus.Warnf("设置媒体资源屏蔽失败（忽略并继续）: %v", err)
	}

	if err = pp.Navigate("https://www.xiaohongshu.com/explore"); err != nil {
		return fmt.Errorf("导航到小红书首页失败: %w", err)
	}

	// 等待前端 Pinia feed store 注水就绪；若被重定向到登录或安全验证页则立即返回
	deadline := time.Now().Add(20 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		res, evalErr := pp.Eval(`() => {
			const url = location.href || "";
			if (url.includes("captcha") || url.includes("website-login") || url.includes("/login")) {
				return "RISK_OR_AUTH:" + url;
			}
			const fs = document.querySelector("#app")?.__vue_app__?.config?.globalProperties?.$pinia?._s?.get("feed");
			if (fs && Array.isArray(fs.feeds) && fs.feeds.length > 0 && typeof fs.fetchFeeds === "function") {
				return "READY";
			}
			return "WAIT";
		}`)
		if evalErr == nil {
			state := res.Value.String()
			if strings.HasPrefix(state, "RISK_OR_AUTH:") {
				return fmt.Errorf("%w (url=%s)", errWarmFeedRiskOrAuth, strings.TrimPrefix(state, "RISK_OR_AUTH:"))
			}
			if state == "READY" {
				ready = true
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	if !ready {
		return fmt.Errorf("等待小红书首页 Pinia feedStore 就绪超时")
	}

	// 启动时预热一次 edith.xiaohongshu.com 的 HTTP/2 连接与服务端游标池，让后续 fast 请求首跳即亚秒级
	_, primeErr := pp.Eval(`async () => {
		const fs = document.querySelector("#app").__vue_app__.config.globalProperties.$pinia._s.get("feed");
		fs.feeds = [];
		await fs.fetchFeeds({ refreshType: 3 });
		return true;
	}`)
	if primeErr != nil {
		logrus.Warnf("常驻首页预热请求失败（保留页面继续）: %v", primeErr)
	}

	w.browser = b
	w.page = page
	logrus.Info("常驻预热浏览器已就绪（已屏蔽图片/视频/字体 CDN）")
	return nil
}

// Fetch 在常驻页面内执行一次首页刷新（mode 为 fast 或 top）。
func (w *warmFeedsRunner) Fetch(ctx context.Context, mode string) (feeds []xiaohongshu.Feed, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureReadyLocked(ctx); err != nil {
		return nil, err
	}

	defer func() {
		if r := recover(); r != nil {
			w.closeLocked()
			err = fmt.Errorf("常驻首页刷新异常: %v", r)
		}
	}()

	useTop := mode == feedModeTop
	pp := w.page.Context(ctx).Timeout(25 * time.Second)
	res, evalErr := pp.Eval(`async (useTop) => {
		const url = location.href || "";
		if (url.includes("captcha") || url.includes("website-login") || url.includes("/login")) {
			return JSON.stringify({ ok: false, error: "RISK_OR_AUTH", url });
		}
		const fs = document.querySelector("#app")?.__vue_app__?.config?.globalProperties?.$pinia?._s?.get("feed");
		if (!fs || typeof fs.fetchFeeds !== "function") {
			return JSON.stringify({ ok: false, error: "NO_FEED_STORE", url });
		}
		fs.feeds = [];
		if (useTop) {
			if (typeof fs.resetQuery === "function") fs.resetQuery();
			await fs.fetchFeeds({ refreshType: 1 });
		} else {
			await fs.fetchFeeds({ refreshType: 3 });
		}
		return JSON.stringify({ ok: true, url: location.href || "", feeds: fs.feeds || [] });
	}`, useTop)
	if evalErr != nil {
		w.closeLocked()
		return nil, fmt.Errorf("常驻页面执行 fetchFeeds 失败: %w", evalErr)
	}

	parsed, parseErr := parseWarmFeedsPayload(res.Value.String())
	if parseErr != nil {
		w.closeLocked()
		return nil, parseErr
	}
	return parsed, nil
}

type warmDetailEvalPayload struct {
	OK       bool                    `json:"ok"`
	Error    string                  `json:"error"`
	URL      string                  `json:"url"`
	Note     xiaohongshu.FeedDetail  `json:"note"`
	Comments xiaohongshu.CommentList `json:"comments"`
}

func parseWarmDetailPayload(raw string, expectedFeedID string) (*xiaohongshu.FeedDetailResponse, error) {
	var payload warmDetailEvalPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("解析常驻笔记详情返回失败: %w", err)
	}
	if payload.Error == "RISK_OR_AUTH" {
		return nil, fmt.Errorf("%w (url=%s)", errWarmFeedRiskOrAuth, payload.URL)
	}
	if payload.Error != "" {
		return nil, fmt.Errorf("常驻笔记详情执行失败: %s (url=%s)", payload.Error, payload.URL)
	}
	if payload.Note.Type == "" {
		return nil, fmt.Errorf("常驻笔记详情返回为空 (feed_id=%s)", expectedFeedID)
	}
	if payload.Note.NoteID == "" {
		payload.Note.NoteID = expectedFeedID
	}
	if payload.Comments.List == nil {
		payload.Comments.List = []xiaohongshu.Comment{}
	}
	return &xiaohongshu.FeedDetailResponse{
		Note:     payload.Note,
		Comments: payload.Comments,
	}, nil
}

// FetchDetail 在常驻 /explore 页面内通过小红书原生 Pinia noteRequest.fetchNote / fetchComments
// 并行拉取笔记详情与评论，复用已预热的 HTTP/2 连接，避免每次打开详情页冷启动浏览器。
func (w *warmFeedsRunner) FetchDetail(ctx context.Context, feedID, xsecToken string, loadAllComments bool, config xiaohongshu.CommentLoadConfig) (detail *xiaohongshu.FeedDetailResponse, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureReadyLocked(ctx); err != nil {
		return nil, err
	}

	defer func() {
		if r := recover(); r != nil {
			w.closeLocked()
			err = fmt.Errorf("常驻笔记详情异常: %v", r)
		}
	}()

	maxComments := config.MaxCommentItems
	if maxComments <= 0 {
		maxComments = 20
	}
	maxRepliesThreshold := config.MaxRepliesThreshold
	if maxRepliesThreshold <= 0 {
		maxRepliesThreshold = 10
	}

	timeout := 25 * time.Second
	if loadAllComments {
		timeout = 90 * time.Second
	}
	pp := w.page.Context(ctx).Timeout(timeout)
	res, evalErr := pp.Eval(`async (feedID, xsecToken, loadAll, maxComments, clickMoreReplies, maxRepliesThreshold) => {
		const isRiskOrAuth = (u) => u.includes("captcha") || u.includes("website-login") || u.includes("/login");
		const url = location.href || "";
		if (isRiskOrAuth(url)) {
			return JSON.stringify({ ok: false, error: "RISK_OR_AUTH", url });
		}
		const pinia = document.querySelector("#app")?.__vue_app__?.config?.globalProperties?.$pinia?._s;
		const ns = pinia?.get("note");
		const nr = ns?.noteRequest;
		if (!ns || !nr || typeof nr.fetchNote !== "function" || typeof nr.fetchComments !== "function") {
			return JSON.stringify({ ok: false, error: "NO_NOTE_STORE", url });
		}

		try {
			const existing = ns.getNoteDetailByNoteId(feedID);
			const seedNote = (existing && existing.note && existing.note.type)
				? Object.assign({}, existing.note, { noteId: feedID, xsecToken: xsecToken })
				: { noteId: feedID, xsecToken: xsecToken };
			ns.updateNoteByNoteId(feedID, {
				note: seedNote,
				comments: { list: [], cursor: "", hasMore: true, loading: false },
			});

			await Promise.all([
				nr.fetchNote(feedID, undefined, true, { xsecToken: xsecToken, xsecSource: "pc_feed" }),
				nr.fetchComments(feedID, "", true),
			]);

			const postUrl = location.href || "";
			if (isRiskOrAuth(postUrl)) {
				return JSON.stringify({ ok: false, error: "RISK_OR_AUTH", url: postUrl });
			}

			let entry = ns.getNoteDetailByNoteId(feedID);
			if (!entry || !entry.note || !entry.note.type) {
				return JSON.stringify({ ok: false, error: "NOTE_EMPTY", url: postUrl });
			}

			if (loadAll) {
				let pages = 1;
				while (pages < 50) {
					const cur = ns.getNoteDetailByNoteId(feedID)?.comments;
					if (!cur || !cur.hasMore || (cur.list?.length || 0) >= maxComments) {
						break;
					}
					const prevLen = cur.list?.length || 0;
					await nr.fetchComments(feedID, "", false);
					const afterLen = ns.getNoteDetailByNoteId(feedID)?.comments?.list?.length || 0;
					if (afterLen <= prevLen) {
						break;
					}
					pages++;
				}

				if (clickMoreReplies && typeof nr.fetchSubComments === "function") {
					const list = ns.getNoteDetailByNoteId(feedID)?.comments?.list || [];
					const limit = Math.min(list.length, maxComments);
					for (let i = 0; i < limit; i++) {
						const c = list[i];
						const subCount = Number(c?.subCommentCount || 0);
						if (!c || !c.hasMore || (maxRepliesThreshold > 0 && subCount > maxRepliesThreshold)) {
							continue;
						}
						let subPages = 0;
						while (c.hasMore && subPages < 20) {
							const prevSub = c.subComments?.length || 0;
							await nr.fetchSubComments(c, feedID);
							if ((c.subComments?.length || 0) <= prevSub) {
								break;
							}
							subPages++;
						}
					}
				}
			}

			entry = ns.getNoteDetailByNoteId(feedID);
			const note = entry?.note ? Object.assign({}, entry.note, {
				noteId: entry.note.noteId || feedID,
				xsecToken: entry.note.xsecToken || xsecToken,
			}) : null;
			const rawComments = entry?.comments || {};
			const comments = {
				list: Array.isArray(rawComments.list) ? rawComments.list : [],
				cursor: rawComments.cursor || "",
				hasMore: !!rawComments.hasMore,
			};
			return JSON.stringify({ ok: true, url: location.href || "", note, comments });
		} finally {
			// 保留最近最多 32 条笔记的 noteDetailMap（配合前端 wrappedFetchNote 的 1s 去重缓存），避免内存无限增长
			try {
				const keys = Object.keys(ns.noteDetailMap || {});
				if (keys.length > 32) {
					for (const k of keys) {
						if (k !== feedID) {
							ns.deleteNoteDetailByNoteId(k);
							if (Object.keys(ns.noteDetailMap || {}).length <= 32) break;
						}
					}
				}
			} catch {}
		}
	}`, feedID, xsecToken, loadAllComments, maxComments, config.ClickMoreReplies, maxRepliesThreshold)
	if evalErr != nil {
		w.closeLocked()
		return nil, fmt.Errorf("常驻页面执行 fetchNote 失败: %w", evalErr)
	}

	parsed, parseErr := parseWarmDetailPayload(res.Value.String(), feedID)
	if parseErr != nil {
		// fetchNote 失败时小红书前端会在 400ms 后触发 router.back()，直接销毁常驻页避免脏状态
		w.closeLocked()
		return nil, parseErr
	}
	return parsed, nil
}

type warmSearchFilterParam struct {
	Type string   `json:"type"`
	Tags []string `json:"tags"`
}

type warmSearchParams struct {
	Sort     string                  `json:"sort"`
	NoteType int                     `json:"noteType"`
	Filters  []warmSearchFilterParam `json:"filters"`
}

var (
	warmSearchSortMap = map[string]string{
		"":     "general",
		"综合":   "general",
		"最新":   "time_descending",
		"最多点赞": "popularity_descending",
		"最多评论": "comment_descending",
		"最多收藏": "collect_descending",
	}
	warmSearchNoteTypeTagMap = map[string]string{
		"":   "不限",
		"不限": "不限",
		"视频": "视频笔记",
		"图文": "普通笔记",
	}
	warmSearchNoteTypeIntMap = map[string]int{
		"":   0,
		"不限": 0,
		"视频": 1,
		"图文": 2,
	}
	warmSearchPublishTimeAllowed = map[string]bool{"": true, "不限": true, "一天内": true, "一周内": true, "半年内": true}
	warmSearchScopeAllowed       = map[string]bool{"": true, "不限": true, "已看过": true, "未看过": true, "已关注": true}
	warmSearchLocationAllowed    = map[string]bool{"": true, "不限": true, "同城": true, "附近": true}
)

// buildWarmSearchParams 校验并将 FilterOption 转换为小红书原生 searchContext 参数。
// 多个 FilterOption 合并时同一组以最后一个非空值为准，与上游 collectFilters 语义一致。
func buildWarmSearchParams(filters []xiaohongshu.FilterOption) (warmSearchParams, error) {
	var merged xiaohongshu.FilterOption
	for _, f := range filters {
		if f.SortBy != "" {
			if _, ok := warmSearchSortMap[f.SortBy]; !ok {
				return warmSearchParams{}, fmt.Errorf("排序依据 不支持 %q，可选：综合、最新、最多点赞、最多评论、最多收藏", f.SortBy)
			}
			merged.SortBy = f.SortBy
		}
		if f.NoteType != "" {
			if _, ok := warmSearchNoteTypeTagMap[f.NoteType]; !ok {
				return warmSearchParams{}, fmt.Errorf("笔记类型 不支持 %q，可选：不限、视频、图文", f.NoteType)
			}
			merged.NoteType = f.NoteType
		}
		if f.PublishTime != "" {
			if !warmSearchPublishTimeAllowed[f.PublishTime] {
				return warmSearchParams{}, fmt.Errorf("发布时间 不支持 %q，可选：不限、一天内、一周内、半年内", f.PublishTime)
			}
			merged.PublishTime = f.PublishTime
		}
		if f.SearchScope != "" {
			if !warmSearchScopeAllowed[f.SearchScope] {
				return warmSearchParams{}, fmt.Errorf("搜索范围 不支持 %q，可选：不限、已看过、未看过、已关注", f.SearchScope)
			}
			merged.SearchScope = f.SearchScope
		}
		if f.Location != "" {
			if !warmSearchLocationAllowed[f.Location] {
				return warmSearchParams{}, fmt.Errorf("位置距离 不支持 %q，可选：不限、同城、附近", f.Location)
			}
			merged.Location = f.Location
		}
	}

	sortID := warmSearchSortMap[merged.SortBy]
	noteTypeTag := warmSearchNoteTypeTagMap[merged.NoteType]
	noteTypeInt := warmSearchNoteTypeIntMap[merged.NoteType]
	publishTime := merged.PublishTime
	if publishTime == "" {
		publishTime = "不限"
	}
	scope := merged.SearchScope
	if scope == "" {
		scope = "不限"
	}
	location := merged.Location
	if location == "" {
		location = "不限"
	}

	return warmSearchParams{
		Sort:     sortID,
		NoteType: noteTypeInt,
		Filters: []warmSearchFilterParam{
			{Type: "sort_type", Tags: []string{sortID}},
			{Type: "filter_note_type", Tags: []string{noteTypeTag}},
			{Type: "filter_note_time", Tags: []string{publishTime}},
			{Type: "filter_note_range", Tags: []string{scope}},
			{Type: "filter_pos_distance", Tags: []string{location}},
		},
	}, nil
}

// Search 在常驻 /explore 页面内通过小红书原生 Pinia searchStore.searchNotes() 执行搜索，
// 跳过冷启浏览器与筛选面板模拟点击。
func (w *warmFeedsRunner) Search(ctx context.Context, keyword string, params warmSearchParams) (feeds []xiaohongshu.Feed, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureReadyLocked(ctx); err != nil {
		return nil, err
	}

	defer func() {
		if r := recover(); r != nil {
			w.closeLocked()
			err = fmt.Errorf("常驻搜索异常: %v", r)
		}
	}()

	filtersJSON, err := json.Marshal(params.Filters)
	if err != nil {
		return nil, fmt.Errorf("序列化搜索筛选参数失败: %w", err)
	}

	pp := w.page.Context(ctx).Timeout(25 * time.Second)
	res, evalErr := pp.Eval(`async (keyword, sortID, noteType, filtersJSON) => {
		const isRiskOrAuth = (u) => u.includes("captcha") || u.includes("website-login") || u.includes("/login");
		const url = location.href || "";
		if (isRiskOrAuth(url)) {
			return JSON.stringify({ ok: false, error: "RISK_OR_AUTH", url });
		}
		const ss = document.querySelector("#app")?.__vue_app__?.config?.globalProperties?.$pinia?._s?.get("search");
		if (!ss || typeof ss.searchNotes !== "function" || typeof ss.setRootSearchId !== "function" || !ss.searchContext) {
			return JSON.stringify({ ok: false, error: "NO_SEARCH_STORE", url });
		}
		if (typeof ss.resetSearchNoteStore === "function") ss.resetSearchNoteStore();
		if (typeof ss.resetSearchFilter === "function") ss.resetSearchFilter();
		ss.searchContext.keyword = keyword;
		ss.searchContext.page = 1;
		ss.searchContext.pageSize = 20;
		ss.searchContext.sort = sortID;
		ss.searchContext.noteType = noteType;
		ss.searchContext.filters = JSON.parse(filtersJSON);
		const sid = ss.setRootSearchId();
		ss.searchContext.searchId = sid;
		const raw = await ss.searchNotes(sid);
		const postUrl = location.href || "";
		if (isRiskOrAuth(postUrl)) {
			return JSON.stringify({ ok: false, error: "RISK_OR_AUTH", url: postUrl });
		}
		if (!raw || !Array.isArray(raw.items)) {
			return JSON.stringify({ ok: false, error: "SEARCH_EMPTY", url: postUrl });
		}
		return JSON.stringify({ ok: true, url: postUrl, feeds: raw.items });
	}`, keyword, params.Sort, params.NoteType, string(filtersJSON))
	if evalErr != nil {
		w.closeLocked()
		return nil, fmt.Errorf("常驻页面执行 searchNotes 失败: %w", evalErr)
	}

	parsed, parseErr := parseWarmFeedsPayload(res.Value.String())
	if parseErr != nil {
		w.closeLocked()
		return nil, parseErr
	}
	return parsed, nil
}
