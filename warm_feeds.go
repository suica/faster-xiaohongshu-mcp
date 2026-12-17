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
