package xiaohongshu

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/sirupsen/logrus"
)

// SearchWithScrollAction 支持滚动加载的搜索操作
type SearchWithScrollAction struct {
	page *rod.Page
}

// NewSearchWithScrollAction 创建支持滚动的搜索操作实例
func NewSearchWithScrollAction(page *rod.Page) *SearchWithScrollAction {
	pp := page.Timeout(60 * time.Second)
	return &SearchWithScrollAction{page: pp}
}

// SearchWithLimit 搜索并滚动加载指定数量的文章
// keyword: 搜索关键词
// limit: 需要获取的文章数量
// filters: 筛选条件（可选）
func (s *SearchWithScrollAction) SearchWithLimit(ctx context.Context, keyword string, limit int, filters ...FilterOption) ([]Feed, error) {
	logrus.Infof("开始搜索: keyword=%s, limit=%d", keyword, limit)

	// 创建带总超时的 context，最多执行 1 分钟
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
	defer cancel()

	page := s.page.Context(timeoutCtx)

	// 1. 导航到搜索页面
	searchURL := makeSearchURL(keyword)
	if err := page.Navigate(searchURL); err != nil {
		return nil, fmt.Errorf("导航到搜索页面失败: %w", err)
	}
	if err := page.WaitStable(3 * time.Second); err != nil {
		return nil, fmt.Errorf("等待页面稳定失败: %w", err)
	}

	// 等待页面数据加载，最多等待 10 秒
	waitStart := time.Now()
	for time.Since(waitStart) < 10*time.Second {
		result, err := page.Eval(`() => window.__INITIAL_STATE__ !== undefined`)
		if err == nil && result.Value.Bool() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	// 再次检查是否成功
	result, err := page.Eval(`() => window.__INITIAL_STATE__ !== undefined`)
	if err != nil || !result.Value.Bool() {
		return nil, fmt.Errorf("页面数据加载超时")
	}

	// 2. 应用筛选条件（如果有）
	if len(filters) > 0 {
		if err := applyFilters(page, filters); err != nil {
			return nil, fmt.Errorf("应用筛选条件失败: %w", err)
		}
	}

	// 3. 滚动加载文章直到达到指定数量
	feeds, err := s.scrollAndCollectFeeds(timeoutCtx, page, limit)
	if err != nil {
		return nil, err
	}

	logrus.Infof("搜索完成，共获取 %d 篇文章", len(feeds))
	return feeds, nil
}

// scrollAndCollectFeeds 滚动页面并收集文章
func (s *SearchWithScrollAction) scrollAndCollectFeeds(ctx context.Context, page *rod.Page, limit int) ([]Feed, error) {
	var allFeeds []Feed
	lastFeedCount := 0
	stagnantChecks := 0
	maxAttempts := 30 // 减少到最多 30 次尝试

	for attempt := 0; attempt < maxAttempts; attempt++ {
		// 检查 context 是否已超时或取消
		select {
		case <-ctx.Done():
			if len(allFeeds) > 0 {
				logrus.Warnf("操作超时，返回已获取的 %d 篇文章", len(allFeeds))
				return allFeeds, nil
			}
			return nil, fmt.Errorf("操作超时: %w", ctx.Err())
		default:
		}
		// 获取当前页面的所有文章
		currentFeeds, err := extractFeedsFromPage(page)
		if err != nil {
			logrus.Warnf("提取文章失败: %v", err)
			continue
		}

		currentCount := len(currentFeeds)
		logrus.Infof("当前文章数: %d/%d (目标: %d)", currentCount, lastFeedCount, limit)

		// 检查是否已达到目标数量
		if currentCount >= limit {
			logrus.Infof("✓ 已达到目标数量: %d", limit)
			allFeeds = currentFeeds[:limit]
			break
		}

		// 检查文章数是否增加
		if currentCount > lastFeedCount {
			logrus.Infof("✓ 文章数增加: %d -> %d", lastFeedCount, currentCount)
			allFeeds = currentFeeds
			lastFeedCount = currentCount
			stagnantChecks = 0
		} else {
			stagnantChecks++
			if stagnantChecks%5 == 0 {
				logrus.Infof("文章数停滞 %d 次", stagnantChecks)
			}
		}

		// 停滞检测：如果连续 5 次没有新内容，提前退出
		if stagnantChecks >= 5 {
			logrus.Info("文章数量停滞超过 5 次，可能已加载完所有文章")
			break
		}

		// 检查是否到达底部
		isAtBottom, err := checkSearchBottom(page)
		if err != nil {
			logrus.Warnf("检查底部失败: %v", err)
		}
		if isAtBottom {
			logrus.Info("已到达搜索结果底部")
			break
		}

		// 滚动页面
		if err := scrollSearchPage(page); err != nil {
			logrus.Warnf("滚动失败: %v", err)
		}

		// 缩短延迟时间：1-2秒随机间隔
		delay := time.Duration(1000+rand.Intn(1000)) * time.Millisecond
		logrus.Debugf("等待 %.2f 秒后继续...", delay.Seconds())

		// 使用可中断的 sleep
		select {
		case <-ctx.Done():
			if len(allFeeds) > 0 {
				logrus.Warnf("操作超时，返回已获取的 %d 篇文章", len(allFeeds))
				return allFeeds, nil
			}
			return nil, fmt.Errorf("操作超时: %w", ctx.Err())
		case <-time.After(delay):
		}
	}

	if len(allFeeds) == 0 {
		return nil, fmt.Errorf("未找到任何文章")
	}

	return allFeeds, nil
}

// extractFeedsFromPage 从页面提取当前所有文章
func extractFeedsFromPage(page *rod.Page) ([]Feed, error) {
	// 使用 Eval 替代 MustEval，避免 panic
	result, err := page.Eval(`() => {
		if (window.__INITIAL_STATE__ &&
		    window.__INITIAL_STATE__.search &&
		    window.__INITIAL_STATE__.search.feeds) {
			const feeds = window.__INITIAL_STATE__.search.feeds;
			const feedsData = feeds.value !== undefined ? feeds.value : feeds._value;
			if (feedsData) {
				return JSON.stringify(feedsData);
			}
		}
		return "";
	}`)
	if err != nil {
		return nil, fmt.Errorf("执行 JS 失败: %w", err)
	}

	resultStr := result.Value.String()
	if resultStr == "" {
		return nil, fmt.Errorf("无法获取文章数据")
	}

	var feeds []Feed
	if err := json.Unmarshal([]byte(resultStr), &feeds); err != nil {
		return nil, fmt.Errorf("解析文章数据失败: %w", err)
	}

	return feeds, nil
}

// scrollSearchPage 滚动搜索页面
func scrollSearchPage(page *rod.Page) error {
	// 先尝试滚动到最后一个文章卡片
	elements, err := page.Timeout(2 * time.Second).Elements("section.note-item")
	if err == nil && len(elements) > 0 {
		lastItem := elements[len(elements)-1]
		if err := lastItem.ScrollIntoView(); err != nil {
			logrus.Warnf("滚动到最后一个文章失败: %v", err)
		}
		// 增加随机延迟：300-800ms
		delay := time.Duration(300+rand.Intn(500)) * time.Millisecond
		time.Sleep(delay)
	}

	// 继续向下滚动一屏
	_, err = page.Eval(`() => {
		window.scrollBy(0, window.innerHeight * 0.8);
		return true;
	}`)
	if err != nil {
		return fmt.Errorf("滚动失败: %w", err)
	}

	// 增加随机延迟：500-1500ms
	delay := time.Duration(500+rand.Intn(1000)) * time.Millisecond
	time.Sleep(delay)
	return nil
}

// checkSearchBottom 检查是否到达搜索结果底部
func checkSearchBottom(page *rod.Page) (bool, error) {
	// 检查是否有"没有更多了"或类似的提示
	result, err := page.Timeout(2 * time.Second).Eval(`() => {
		// 检查是否有底部提示
		const endTexts = ['没有更多了', '已经到底了', '暂无更多'];
		const bodyText = document.body.innerText;
		for (const text of endTexts) {
			if (bodyText.includes(text)) {
				return true;
			}
		}

		// 检查滚动位置
		const scrollHeight = document.documentElement.scrollHeight;
		const scrollTop = document.documentElement.scrollTop || document.body.scrollTop;
		const clientHeight = document.documentElement.clientHeight;

		// 如果已滚动到底部（留一点误差）
		return scrollHeight - scrollTop - clientHeight < 100;
	}`)

	if err != nil {
		return false, err
	}

	return result.Value.Bool(), nil
}

// applyFilters 应用筛选条件
func applyFilters(page *rod.Page, filters []FilterOption) error {
	// 将所有 FilterOption 转换为内部筛选选项
	var allInternalFilters []internalFilterOption
	for _, filter := range filters {
		internalFilters, err := convertToInternalFilters(filter)
		if err != nil {
			return fmt.Errorf("筛选选项转换失败: %w", err)
		}
		allInternalFilters = append(allInternalFilters, internalFilters...)
	}

	// 验证所有内部筛选选项
	for _, filter := range allInternalFilters {
		if err := validateInternalFilterOption(filter); err != nil {
			return fmt.Errorf("筛选选项验证失败: %w", err)
		}
	}

	// 查找并悬停在筛选按钮上
	filterButton, err := page.Timeout(5 * time.Second).Element(`div.filter`)
	if err != nil {
		return fmt.Errorf("找不到筛选按钮: %w", err)
	}
	if err := filterButton.Hover(); err != nil {
		return fmt.Errorf("悬停筛选按钮失败: %w", err)
	}

	// 等待筛选面板出现，最多等待 5 秒
	waitStart := time.Now()
	for time.Since(waitStart) < 5*time.Second {
		result, err := page.Eval(`() => document.querySelector('div.filter-panel') !== null`)
		if err == nil && result.Value.Bool() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 应用所有筛选条件
	for _, filter := range allInternalFilters {
		selector := fmt.Sprintf(`div.filter-panel div.filters:nth-child(%d) div.tags:nth-child(%d)`,
			filter.FiltersIndex, filter.TagsIndex)
		option, err := page.Timeout(3 * time.Second).Element(selector)
		if err != nil {
			return fmt.Errorf("找不到筛选选项 %s: %w", selector, err)
		}
		if err := option.Click(proto.InputMouseButtonLeft, 1); err != nil {
			return fmt.Errorf("点击筛选选项失败: %w", err)
		}
	}

	// 等待页面更新
	if err := page.WaitStable(3 * time.Second); err != nil {
		return fmt.Errorf("等待页面稳定失败: %w", err)
	}

	// 等待页面数据加载
	waitStart = time.Now()
	for time.Since(waitStart) < 10*time.Second {
		result, err := page.Eval(`() => window.__INITIAL_STATE__ !== undefined`)
		if err == nil && result.Value.Bool() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	return nil
}
