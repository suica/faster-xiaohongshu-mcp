package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/go-rod/rod"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/headless_browser"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/downloader"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/xhsutil"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// XiaohongshuService 小红书业务服务
type XiaohongshuService struct {
	logins    loginSessions
	warmFeeds *warmFeedsRunner
}

// NewXiaohongshuService 创建小红书服务实例
func NewXiaohongshuService() *XiaohongshuService {
	return &XiaohongshuService{
		warmFeeds: newWarmFeedsRunner(),
	}
}

// Close 释放服务持有的常驻浏览器资源。
func (s *XiaohongshuService) Close() {
	if s.warmFeeds != nil {
		s.warmFeeds.Close()
	}
}

// PrewarmFeeds 在已存在本地 cookies 且启用 -warm-feeds 时，于后台异步预热常驻浏览器，
// 避免首个 list_feeds 请求承担冷启动耗时；预热失败仅记 warn，不阻塞服务启动。
func (s *XiaohongshuService) PrewarmFeeds() {
	if !configs.WarmFeeds() || s.warmFeeds == nil {
		return
	}
	cookieLoader := cookies.NewLoadCookie(cookies.GetCookiesFilePath())
	data, err := cookieLoader.LoadCookies()
	if err != nil || len(data) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if err := s.warmFeeds.WarmUp(ctx); err != nil {
			logrus.Warnf("启动后台预热常驻首页失败（将在首次请求时重试）: %v", err)
		}
	}()
}

// PublishRequest 发布请求
type PublishRequest struct {
	Title         string   `json:"title" binding:"required"`
	Content       string   `json:"content" binding:"required"`
	Images        []string `json:"images" binding:"required,min=1"`
	Tags          []string `json:"tags,omitempty"`
	AtUsers       []string `json:"at_users,omitempty"`        // 需要 @ 的用户昵称列表
	ScheduleAt    string   `json:"schedule_at,omitempty"`     // 定时发布时间，ISO8601格式，为空则立即发布
	IsOriginal    bool     `json:"is_original,omitempty"`     // 是否声明原创
	IsAIGenerated bool     `json:"is_ai_generated,omitempty"` // 是否声明内容含AI合成
	Visibility    string   `json:"visibility,omitempty"`      // 可见范围: "公开可见"(默认), "仅自己可见", "仅互关好友可见"
	Products      []string `json:"products,omitempty"`        // 商品关键词列表，用于绑定带货商品
}

// LoginStatusResponse 登录状态响应
type LoginStatusResponse struct {
	IsLoggedIn bool   `json:"is_logged_in"`
	Username   string `json:"username,omitempty"` // 当前登录账号的昵称
	UserID     string `json:"user_id,omitempty"`  // 用户唯一标识（个人主页 URL 中的 ID）
}

// LoginQrcodeResponse 登录扫码二维码
type LoginQrcodeResponse struct {
	Timeout    string `json:"timeout"`
	IsLoggedIn bool   `json:"is_logged_in"`
	Img        string `json:"img,omitempty"`
}

// PublishResponse 发布响应
type PublishResponse struct {
	Title   string   `json:"title"`
	Content string   `json:"content"`
	Images  int      `json:"images"`
	AtUsers []string `json:"at_users,omitempty"`
	Status  string   `json:"status"`
}

// PublishVideoRequest 发布视频请求（仅支持本地单个视频文件）
type PublishVideoRequest struct {
	Title         string   `json:"title" binding:"required"`
	Content       string   `json:"content" binding:"required"`
	Video         string   `json:"video" binding:"required"`
	Tags          []string `json:"tags,omitempty"`
	ScheduleAt    string   `json:"schedule_at,omitempty"`     // 定时发布时间，ISO8601格式，为空则立即发布
	IsOriginal    bool     `json:"is_original,omitempty"`     // 是否声明原创
	IsAIGenerated bool     `json:"is_ai_generated,omitempty"` // 是否声明内容含AI合成
	Visibility    string   `json:"visibility,omitempty"`      // 可见范围: "公开可见"(默认), "仅自己可见", "仅互关好友可见"
	Products      []string `json:"products,omitempty"`        // 商品关键词列表，用于绑定带货商品
}

// PublishVideoResponse 发布视频响应
type PublishVideoResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Video   string `json:"video"`
	Status  string `json:"status"`
}

// FeedsListResponse Feeds列表响应
type FeedsListResponse struct {
	Feeds     []xiaohongshu.Feed `json:"feeds"`
	Count     int                `json:"count"`
	Mode      string             `json:"mode,omitempty"`
	ElapsedMs int64              `json:"elapsed_ms,omitempty"`
}

// UserProfileResponse 用户主页响应
type UserProfileResponse struct {
	UserBasicInfo xiaohongshu.UserBasicInfo      `json:"userBasicInfo"`
	Interactions  []xiaohongshu.UserInteractions `json:"interactions"`
	Feeds         []xiaohongshu.Feed             `json:"feeds"`
}

// DeleteCookies 删除 cookies 文件，用于登录重置
func (s *XiaohongshuService) DeleteCookies(ctx context.Context) error {
	if s.warmFeeds != nil {
		s.warmFeeds.Invalidate()
	}
	cookiePath := cookies.GetCookiesFilePath()
	cookieLoader := cookies.NewLoadCookie(cookiePath)
	return cookieLoader.DeleteCookies()
}

// CheckLoginStatus 检查登录状态
func (s *XiaohongshuService) CheckLoginStatus(ctx context.Context) (*LoginStatusResponse, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	loginAction := xiaohongshu.NewLogin(page)

	isLoggedIn, err := loginAction.CheckLoginStatus(ctx)
	if err != nil {
		return nil, err
	}

	response := &LoginStatusResponse{
		IsLoggedIn: isLoggedIn,
	}

	// 已登录时从当前页读取真实账号信息；读不到只记 warn，不影响状态返回。
	if isLoggedIn {
		if user, err := loginAction.CurrentUser(ctx); err != nil {
			logrus.Warnf("failed to get current user info: %v", err)
		} else {
			response.Username = user.Nickname
			response.UserID = user.UserID
		}
	}

	return response, nil
}

// GetLoginQrcode 获取登录的扫码二维码
func (s *XiaohongshuService) GetLoginQrcode(ctx context.Context) (*LoginQrcodeResponse, error) {
	b := newBrowser()
	// 建页和取码都可能 panic。只有后台接手扫码后，才由它关闭浏览器。
	handedOff := false
	defer func() {
		if !handedOff {
			b.Close()
		}
	}()

	page := b.NewPage()
	loginAction := xiaohongshu.NewLogin(page)

	img, loggedIn, err := loginAction.FetchQrcodeImage(ctx)
	if err != nil {
		return nil, err
	}

	timeout := 4 * time.Minute

	if !loggedIn {
		s.waitScanInBackground(loginAction, page, b.Close, timeout)
		handedOff = true
	}

	return &LoginQrcodeResponse{
		Timeout: func() string {
			if loggedIn {
				return "0s"
			}
			return timeout.String()
		}(),
		Img:        img,
		IsLoggedIn: loggedIn,
	}, nil
}

// waitScanInBackground 在后台等用户扫码，扫上了就存 cookie。
//
// 浏览器必须一直活着才检测得到扫码，所以这里不能提前关；但也不能任由它堆积——
// 再取一次二维码就会把上一个还在等的会话关掉，同一时刻只留一个。
func (s *XiaohongshuService) waitScanInBackground(
	loginAction *xiaohongshu.LoginAction, page *rod.Page, closeBrowser func(), timeout time.Duration,
) {
	ctxTimeout, cancel := context.WithTimeout(context.Background(), timeout)
	seq := s.logins.start(cancel)
	logrus.Infof("等待扫码登录，会话 #%d，超时 %s", seq, timeout)

	go func() {
		defer closeBrowser()
		defer cancel()
		defer s.logins.finish(seq)

		if loginAction.WaitForLogin(ctxTimeout) {
			if err := saveCookies(page); err != nil {
				logrus.Errorf("扫码成功但保存 cookies 失败，会话 #%d: %v", seq, err)
				return
			}
			if s.warmFeeds != nil {
				s.warmFeeds.Invalidate()
			}
			logrus.Infof("扫码登录成功，cookies 已保存，会话 #%d", seq)
			return
		}

		// 没等到扫码：要么超时，要么被新取的二维码取代
		logrus.Infof("登录会话 #%d 结束，未检测到扫码（超时或已被新的二维码取代）", seq)
	}()
}

// PublishContent 发布内容
func (s *XiaohongshuService) PublishContent(ctx context.Context, req *PublishRequest) (*PublishResponse, error) {
	// 验证标题长度（小红书限制：最大20个字）
	if xhsutil.CalcTitleLength(req.Title) > 20 {
		return nil, fmt.Errorf("标题长度超过限制")
	}

	imagePaths, err := s.processImages(req.Images)
	if err != nil {
		return nil, err
	}

	var scheduleTime *time.Time
	if req.ScheduleAt != "" {
		t, err := time.Parse(time.RFC3339, req.ScheduleAt)
		if err != nil {
			return nil, fmt.Errorf("定时发布时间格式错误，请使用 ISO8601 格式: %v", err)
		}

		// 校验定时发布时间范围：1小时至14天
		now := time.Now()
		minTime := now.Add(1 * time.Hour)
		maxTime := now.Add(14 * 24 * time.Hour)

		if t.Before(minTime) {
			return nil, fmt.Errorf("定时发布时间必须至少在1小时后，当前设置: %s，最早可选: %s",
				t.Format("2006-01-02 15:04"), minTime.Format("2006-01-02 15:04"))
		}
		if t.After(maxTime) {
			return nil, fmt.Errorf("定时发布时间不能超过14天，当前设置: %s，最晚可选: %s",
				t.Format("2006-01-02 15:04"), maxTime.Format("2006-01-02 15:04"))
		}

		scheduleTime = &t
		logrus.Infof("设置定时发布时间: %s", t.Format("2006-01-02 15:04"))
	}

	content := xiaohongshu.PublishImageContent{
		Title:         req.Title,
		Content:       req.Content,
		Tags:          req.Tags,
		AtUsers:       req.AtUsers,
		ImagePaths:    imagePaths,
		ScheduleTime:  scheduleTime,
		IsOriginal:    req.IsOriginal,
		IsAIGenerated: req.IsAIGenerated,
		Visibility:    req.Visibility,
		Products:      req.Products,
	}

	if err := s.publishContent(ctx, content); err != nil {
		logrus.Errorf("发布内容失败: title=%s %v", content.Title, err)
		return nil, err
	}

	response := &PublishResponse{
		Title:   req.Title,
		Content: req.Content,
		Images:  len(imagePaths),
		AtUsers: req.AtUsers,
		Status:  "发布完成",
	}

	return response, nil
}

// processImages 处理图片列表，支持URL下载和本地路径
func (s *XiaohongshuService) processImages(images []string) ([]string, error) {
	processor := downloader.NewImageProcessor()
	return processor.ProcessImages(images)
}

// publishContent 执行内容发布
func (s *XiaohongshuService) publishContent(ctx context.Context, content xiaohongshu.PublishImageContent) error {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action, err := xiaohongshu.NewPublishImageAction(page)
	if err != nil {
		return err
	}

	return action.Publish(ctx, content)
}

// PublishVideo 发布视频（本地文件）
func (s *XiaohongshuService) PublishVideo(ctx context.Context, req *PublishVideoRequest) (*PublishVideoResponse, error) {
	// 标题长度校验（小红书限制：最大20个字）
	if xhsutil.CalcTitleLength(req.Title) > 20 {
		return nil, fmt.Errorf("标题长度超过限制")
	}

	// 本地视频文件校验
	if req.Video == "" {
		return nil, fmt.Errorf("必须提供本地视频文件")
	}
	if _, err := os.Stat(req.Video); err != nil {
		return nil, fmt.Errorf("视频文件不存在或不可访问: %v", err)
	}

	var scheduleTime *time.Time
	if req.ScheduleAt != "" {
		t, err := time.Parse(time.RFC3339, req.ScheduleAt)
		if err != nil {
			return nil, fmt.Errorf("定时发布时间格式错误，请使用 ISO8601 格式: %v", err)
		}

		// 校验定时发布时间范围：1小时至14天
		now := time.Now()
		minTime := now.Add(1 * time.Hour)
		maxTime := now.Add(14 * 24 * time.Hour)

		if t.Before(minTime) {
			return nil, fmt.Errorf("定时发布时间必须至少在1小时后，当前设置: %s，最早可选: %s",
				t.Format("2006-01-02 15:04"), minTime.Format("2006-01-02 15:04"))
		}
		if t.After(maxTime) {
			return nil, fmt.Errorf("定时发布时间不能超过14天，当前设置: %s，最晚可选: %s",
				t.Format("2006-01-02 15:04"), maxTime.Format("2006-01-02 15:04"))
		}

		scheduleTime = &t
		logrus.Infof("设置定时发布时间: %s", t.Format("2006-01-02 15:04"))
	}

	content := xiaohongshu.PublishVideoContent{
		Title:         req.Title,
		Content:       req.Content,
		Tags:          req.Tags,
		VideoPath:     req.Video,
		ScheduleTime:  scheduleTime,
		IsOriginal:    req.IsOriginal,
		IsAIGenerated: req.IsAIGenerated,
		Visibility:    req.Visibility,
		Products:      req.Products,
	}

	if err := s.publishVideo(ctx, content); err != nil {
		return nil, err
	}

	resp := &PublishVideoResponse{
		Title:   req.Title,
		Content: req.Content,
		Video:   req.Video,
		Status:  "发布完成",
	}
	return resp, nil
}

// publishVideo 执行视频发布
func (s *XiaohongshuService) publishVideo(ctx context.Context, content xiaohongshu.PublishVideoContent) error {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action, err := xiaohongshu.NewPublishVideoAction(page)
	if err != nil {
		return err
	}

	return action.PublishVideo(ctx, content)
}

// ListFeeds 获取Feeds列表（默认模式由 -warm-feeds 开关决定）
func (s *XiaohongshuService) ListFeeds(ctx context.Context) (*FeedsListResponse, error) {
	return s.ListFeedsWithMode(ctx, "")
}

// ListFeedsWithMode 按指定模式获取首页 Feeds 列表：
//   - fast: 常驻预热浏览器 + 屏蔽媒体 CDN + 原生 Pinia cursor 刷新（通常 200-600ms）
//   - top:  常驻预热浏览器顶部全量重排（跳过冷启动，约 1.2-1.7s）
//   - cold: 每次冷启浏览器整页加载（上游原行为）
func (s *XiaohongshuService) ListFeedsWithMode(ctx context.Context, requestedMode string) (*FeedsListResponse, error) {
	mode, err := resolveFeedMode(requestedMode, configs.WarmFeeds())
	if err != nil {
		return nil, err
	}

	start := time.Now()
	if mode == feedModeFast || mode == feedModeTop {
		if s.warmFeeds == nil {
			s.warmFeeds = newWarmFeedsRunner()
		}
		feeds, warmErr := s.warmFeeds.Fetch(ctx, mode)
		if warmErr == nil {
			return &FeedsListResponse{
				Feeds:     feeds,
				Count:     len(feeds),
				Mode:      mode,
				ElapsedMs: time.Since(start).Milliseconds(),
			}, nil
		}
		if errors.Is(warmErr, errWarmFeedRiskOrAuth) {
			return nil, warmErr
		}
		logrus.Warnf("常驻首页刷新(%s)失败，自动降级为冷启动模式: %v", mode, warmErr)
		feeds, coldErr := s.listFeedsCold(ctx)
		if coldErr != nil {
			return nil, coldErr
		}
		return &FeedsListResponse{
			Feeds:     feeds,
			Count:     len(feeds),
			Mode:      "cold_fallback",
			ElapsedMs: time.Since(start).Milliseconds(),
		}, nil
	}

	feeds, err := s.listFeedsCold(ctx)
	if err != nil {
		return nil, err
	}
	return &FeedsListResponse{
		Feeds:     feeds,
		Count:     len(feeds),
		Mode:      feedModeCold,
		ElapsedMs: time.Since(start).Milliseconds(),
	}, nil
}

func (s *XiaohongshuService) listFeedsCold(ctx context.Context) ([]xiaohongshu.Feed, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewFeedsListAction(page)

	feeds, err := action.GetFeedsList(ctx)
	if err != nil {
		logrus.Errorf("获取 Feeds 列表失败: %v", err)
		return nil, err
	}
	return feeds, nil
}

func (s *XiaohongshuService) SearchFeeds(ctx context.Context, keyword string, filters ...xiaohongshu.FilterOption) (*FeedsListResponse, error) {
	params, err := buildWarmSearchParams(filters)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	if configs.WarmFeeds() {
		if s.warmFeeds == nil {
			s.warmFeeds = newWarmFeedsRunner()
		}
		feeds, warmErr := s.warmFeeds.Search(ctx, keyword, params)
		if warmErr == nil {
			return &FeedsListResponse{
				Feeds:     feeds,
				Count:     len(feeds),
				Mode:      feedModeFast,
				ElapsedMs: time.Since(start).Milliseconds(),
			}, nil
		}
		if errors.Is(warmErr, errWarmFeedRiskOrAuth) {
			return nil, warmErr
		}
		logrus.Warnf("常驻搜索(%q)失败，自动降级为冷启动模式: %v", keyword, warmErr)
		feeds, coldErr := s.searchFeedsCold(ctx, keyword, filters...)
		if coldErr != nil {
			return nil, coldErr
		}
		return &FeedsListResponse{
			Feeds:     feeds,
			Count:     len(feeds),
			Mode:      "cold_fallback",
			ElapsedMs: time.Since(start).Milliseconds(),
		}, nil
	}

	feeds, err := s.searchFeedsCold(ctx, keyword, filters...)
	if err != nil {
		return nil, err
	}
	return &FeedsListResponse{
		Feeds:     feeds,
		Count:     len(feeds),
		Mode:      feedModeCold,
		ElapsedMs: time.Since(start).Milliseconds(),
	}, nil
}

func (s *XiaohongshuService) searchFeedsCold(ctx context.Context, keyword string, filters ...xiaohongshu.FilterOption) ([]xiaohongshu.Feed, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewSearchAction(page)
	return action.Search(ctx, keyword, filters...)
}

// GetFeedDetail 获取Feed详情
func (s *XiaohongshuService) GetFeedDetail(ctx context.Context, feedID, xsecToken string, loadAllComments bool) (*FeedDetailResponse, error) {
	return s.GetFeedDetailWithConfig(ctx, feedID, xsecToken, loadAllComments, xiaohongshu.DefaultCommentLoadConfig())
}

// GetFeedDetailWithConfig 使用配置获取Feed详情
func (s *XiaohongshuService) GetFeedDetailWithConfig(ctx context.Context, feedID, xsecToken string, loadAllComments bool, config xiaohongshu.CommentLoadConfig) (*FeedDetailResponse, error) {
	start := time.Now()
	if configs.WarmFeeds() {
		if s.warmFeeds == nil {
			s.warmFeeds = newWarmFeedsRunner()
		}
		result, warmErr := s.warmFeeds.FetchDetail(ctx, feedID, xsecToken, loadAllComments, config)
		if warmErr == nil {
			return &FeedDetailResponse{
				FeedID:    feedID,
				Data:      result,
				Mode:      feedModeFast,
				ElapsedMs: time.Since(start).Milliseconds(),
			}, nil
		}
		if errors.Is(warmErr, errWarmFeedRiskOrAuth) {
			return nil, warmErr
		}
		logrus.Warnf("常驻笔记详情(%s)失败，自动降级为冷启动模式: %v", feedID, warmErr)
		result, coldErr := s.getFeedDetailCold(ctx, feedID, xsecToken, loadAllComments, config)
		if coldErr != nil {
			return nil, coldErr
		}
		return &FeedDetailResponse{
			FeedID:    feedID,
			Data:      result,
			Mode:      "cold_fallback",
			ElapsedMs: time.Since(start).Milliseconds(),
		}, nil
	}

	result, err := s.getFeedDetailCold(ctx, feedID, xsecToken, loadAllComments, config)
	if err != nil {
		return nil, err
	}
	return &FeedDetailResponse{
		FeedID:    feedID,
		Data:      result,
		Mode:      feedModeCold,
		ElapsedMs: time.Since(start).Milliseconds(),
	}, nil
}

func (s *XiaohongshuService) getFeedDetailCold(ctx context.Context, feedID, xsecToken string, loadAllComments bool, config xiaohongshu.CommentLoadConfig) (*xiaohongshu.FeedDetailResponse, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewFeedDetailAction(page)
	return action.GetFeedDetailWithConfig(ctx, feedID, xsecToken, loadAllComments, config)
}

// UserProfile 获取用户信息
func (s *XiaohongshuService) UserProfile(ctx context.Context, userID, xsecToken, tab string) (*UserProfileResponse, error) {
	parsed, err := xiaohongshu.ParseProfileTab(tab)
	if err != nil {
		return nil, err
	}

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewUserProfileAction(page)

	result, err := action.UserProfile(ctx, userID, xsecToken, parsed)
	if err != nil {
		return nil, err
	}
	response := &UserProfileResponse{
		UserBasicInfo: result.UserBasicInfo,
		Interactions:  result.Interactions,
		Feeds:         result.Feeds,
	}

	return response, nil

}

// PostCommentToFeed 发表评论到Feed
func (s *XiaohongshuService) PostCommentToFeed(ctx context.Context, feedID, xsecToken, content string) (*PostCommentResponse, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewCommentFeedAction(page)

	if err := action.PostComment(ctx, feedID, xsecToken, content); err != nil {
		return nil, err
	}

	return &PostCommentResponse{FeedID: feedID, Success: true, Message: "评论发表成功"}, nil
}

// LikeFeed 点赞笔记
func (s *XiaohongshuService) LikeFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewLikeAction(page)
	if err := action.Like(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "点赞成功或已点赞"}, nil
}

// UnlikeFeed 取消点赞笔记
func (s *XiaohongshuService) UnlikeFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewLikeAction(page)
	if err := action.Unlike(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "取消点赞成功或未点赞"}, nil
}

// FavoriteFeed 收藏笔记
func (s *XiaohongshuService) FavoriteFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewFavoriteAction(page)
	if err := action.Favorite(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "收藏成功或已收藏"}, nil
}

// UnfavoriteFeed 取消收藏笔记
func (s *XiaohongshuService) UnfavoriteFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewFavoriteAction(page)
	if err := action.Unfavorite(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "取消收藏成功或未收藏"}, nil
}

// ReplyCommentToFeed 回复指定评论
func (s *XiaohongshuService) ReplyCommentToFeed(ctx context.Context, feedID, xsecToken, commentID, userID, content string) (*ReplyCommentResponse, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	action := xiaohongshu.NewCommentFeedAction(page)

	if err := action.ReplyToComment(ctx, feedID, xsecToken, commentID, userID, content); err != nil {
		return nil, err
	}

	return &ReplyCommentResponse{
		FeedID:          feedID,
		TargetCommentID: commentID,
		TargetUserID:    userID,
		Success:         true,
		Message:         "评论回复成功",
	}, nil
}

// GetUnreadCount 获取通知未读数
func (s *XiaohongshuService) GetUnreadCount(ctx context.Context) (*xiaohongshu.NotificationCount, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	return xiaohongshu.NewNotificationAction(page).UnreadCount(ctx)
}

// ListNotifications 获取指定分区的通知列表
func (s *XiaohongshuService) ListNotifications(ctx context.Context, tab string, limit int) (*xiaohongshu.NotificationList, error) {
	parsed, err := xiaohongshu.ParseNotificationTab(tab)
	if err != nil {
		return nil, err
	}

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	return xiaohongshu.NewNotificationAction(page).List(ctx, parsed, limit)
}

// GetCreatorStats 获取创作者中心数据看板
func (s *XiaohongshuService) GetCreatorStats(ctx context.Context, days int) (*xiaohongshu.CreatorStats, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	return xiaohongshu.NewCreatorStatsAction(page).Overview(ctx, days)
}

// GetNoteStats 获取单篇笔记的数据详情
func (s *XiaohongshuService) GetNoteStats(ctx context.Context, noteID string) (*xiaohongshu.NoteStats, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	return xiaohongshu.NewCreatorStatsAction(page).Note(ctx, noteID)
}

// LikeNotification 给通知里的评论点赞或取消点赞
func (s *XiaohongshuService) LikeNotification(ctx context.Context, commentID string, unlike bool) (*xiaohongshu.NotificationLikeResult, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	return xiaohongshu.NewNotificationAction(page).Like(ctx, commentID, unlike)
}

// ReplyNotification 在通知页就地回复评论
func (s *XiaohongshuService) ReplyNotification(ctx context.Context, commentID, content string) (*xiaohongshu.NotificationReplyResult, error) {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	return xiaohongshu.NewNotificationAction(page).Reply(ctx, commentID, content)
}

// 不要再 defer page.Close()：rod 的 Page.Close 用不带超时的 ctx 等 TargetDestroyed，
// 页面卡住时会永远等下去，b.Close() 就轮不到执行（#932）。
func newBrowser() *headless_browser.Browser {
	return browser.NewBrowser(configs.IsHeadless(),
		browser.WithFingerprintSeed(configs.FingerprintSeed()),
		browser.WithProxy(configs.Proxy()),
	)
}

func saveCookies(page *rod.Page) error {
	cks, err := page.Browser().GetCookies()
	if err != nil {
		return err
	}

	data, err := json.Marshal(cks)
	if err != nil {
		return err
	}

	cookieLoader := cookies.NewLoadCookie(cookies.GetCookiesFilePath())
	return cookieLoader.SaveCookies(data)
}

// withBrowserPage 执行需要浏览器页面的操作的通用函数
func withBrowserPage(fn func(*rod.Page) error) error {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()

	return fn(page)
}

// GetMyProfile 获取当前登录用户的个人信息
func (s *XiaohongshuService) GetMyProfile(ctx context.Context, tab string) (*UserProfileResponse, error) {
	parsed, err := xiaohongshu.ParseProfileTab(tab)
	if err != nil {
		return nil, err
	}

	var result *xiaohongshu.UserProfileResponse

	err = withBrowserPage(func(page *rod.Page) error {
		action := xiaohongshu.NewUserProfileAction(page)
		result, err = action.GetMyProfileViaSidebar(ctx, parsed)
		return err
	})

	if err != nil {
		return nil, err
	}

	response := &UserProfileResponse{
		UserBasicInfo: result.UserBasicInfo,
		Interactions:  result.Interactions,
		Feeds:         result.Feeds,
	}

	return response, nil
}
