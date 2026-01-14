package xiaohongshu

import (
	"context"
	"math/rand"
	"regexp"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// 正则表达式预编译，提高性能
var topicRegex = regexp.MustCompile(`#([^#\[\]]+)\[话题\]#`)

// TopicItem 话题项
type TopicItem struct {
	Topic string `json:"topic"` // 话题名称
	// 后续可扩展字段，如：Count, Weight, Category 等
}

// TopicExtractionResult 话题提取结果
type TopicExtractionResult struct {
	Topics []TopicItem `json:"topics"` // 提取的话题列表
	Total  int         `json:"total"`  // 话题总数
}

// ExtractTopicsAction 话题提取操作
type ExtractTopicsAction struct {
	searchWithScrollAction *SearchWithScrollAction
	feedDetailAction       *FeedDetailAction
}

// NewExtractTopicsAction 创建话题提取操作实例
func NewExtractTopicsAction(searchWithScrollAction *SearchWithScrollAction, feedDetailAction *FeedDetailAction) *ExtractTopicsAction {
	return &ExtractTopicsAction{
		searchWithScrollAction: searchWithScrollAction,
		feedDetailAction:       feedDetailAction,
	}
}

// ExtractTopics 从搜索结果中提取话题（边滚动边查看，模拟真人浏览）
// keyword: 搜索关键词
// limit: 限制处理的卡片数量，最大支持 21 个（页面限制）
func (e *ExtractTopicsAction) ExtractTopics(ctx context.Context, keyword string, limit int) (*TopicExtractionResult, error) {
	// 硬性上限：最多处理 21 个卡片（页面状态在第 22 个卡片后会异常）
	const maxLimit = 21
	if limit > maxLimit {
		logrus.Warnf("请求的 limit=%d 超过最大值 %d，自动调整为 %d", limit, maxLimit, maxLimit)
		limit = maxLimit
	}

	logrus.Infof("开始提取话题: keyword=%s, limit=%d", keyword, limit)

	// 使用渐进式提取：边滚动边查看详情
	return e.extractTopicsProgressively(ctx, keyword, limit)
}

// extractTopicsProgressively 渐进式提取话题：边滚动边查看
func (e *ExtractTopicsAction) extractTopicsProgressively(ctx context.Context, keyword string, limit int) (*TopicExtractionResult, error) {
	page := e.searchWithScrollAction.page
	topicSet := make(map[string]bool)
	processedIDs := make(map[string]bool) // 记录已处理的卡片ID，避免重复
	processedCount := 0
	consecutiveErrors := 0        // 连续获取详情错误次数
	consecutiveExtractErrors := 0 // 连续提取列表错误次数

	// 1. 首次搜索，获取第一批卡片
	searchURL := makeSearchURL(keyword)
	page.MustNavigate(searchURL)
	page.MustWaitStable()
	page.MustWait(`() => window.__INITIAL_STATE__ !== undefined`)

	lastFeedCount := 0
	stagnantChecks := 0
	maxScrollAttempts := 50

	for attempt := 0; attempt < maxScrollAttempts && processedCount < limit; attempt++ {
		// 检查 context
		select {
		case <-ctx.Done():
			logrus.Warnf("操作被取消，已提取 %d 个话题（处理 %d 个卡片）", len(topicSet), processedCount)
			return e.buildResult(topicSet), nil
		default:
		}

		// 2. 获取当前页面的所有卡片
		feeds, err := extractFeedsFromPage(page)
		if err != nil {
			consecutiveExtractErrors++
			logrus.Warnf("提取卡片列表失败 (第 %d 次): %v", consecutiveExtractErrors, err)

			// 连续提取失败超过 3 次，可能页面状态异常，提前返回
			if consecutiveExtractErrors >= 3 {
				logrus.Warnf("连续提取列表失败 %d 次，提前返回已提取的 %d 个话题（已处理 %d 个卡片）",
					consecutiveExtractErrors, len(topicSet), processedCount)
				return e.buildResult(topicSet), nil
			}
			continue
		}
		// 重置提取错误计数
		consecutiveExtractErrors = 0

		currentCount := len(feeds)
		logrus.Infof("当前页面卡片数: %d (已处理: %d/%d, 已提取话题: %d)", currentCount, processedCount, limit, len(topicSet))

		// 3. 处理新出现的卡片
		newFeedsProcessed := 0
		for _, feed := range feeds {
			// 检查是否已达到 limit
			if processedCount >= limit {
				logrus.Infof("已达到处理上限 %d，停止处理", limit)
				return e.buildResult(topicSet), nil
			}

			// 跳过已处理的卡片
			if processedIDs[feed.ID] {
				continue
			}

			// 检查 context
			select {
			case <-ctx.Done():
				logrus.Warnf("操作被取消，返回已提取的 %d 个话题", len(topicSet))
				return e.buildResult(topicSet), nil
			default:
			}

			// 标记为已处理
			processedIDs[feed.ID] = true
			processedCount++
			newFeedsProcessed++

			logrus.Infof("处理第 %d/%d 个卡片: ID=%s, ModelType=%s (已提取话题: %d)", processedCount, limit, feed.ID, feed.ModelType, len(topicSet))

			// 跳过 hot_query 类型的卡片（这不是真实笔记）
			if feed.ModelType == "hot_query" {
				logrus.Infof("跳过 hot_query 类型卡片 (ID=%s)", feed.ID)
				continue
			}

			// 获取详情
			detail, err := e.feedDetailAction.GetFeedDetail(ctx, feed.ID, feed.XsecToken, false, DefaultCommentLoadConfig())
			if err != nil {
				// 区分"笔记不可访问"（平台限制，正常情况）和真正的错误
				errMsg := err.Error()
				if strings.Contains(errMsg, "笔记不可访问") {
					// 笔记不可访问是正常情况，不计入错误次数，直接跳过
					logrus.Infof("笔记不可访问 (ID=%s)，跳过", feed.ID)
					continue
				}

				// 真正的错误才累积计数
				consecutiveErrors++
				logrus.Warnf("获取卡片详情失败 (ID=%s): %v，跳过 (连续失败: %d 次)", feed.ID, err, consecutiveErrors)

				// 连续真实错误过多，可能系统有问题
				if consecutiveErrors >= 10 {
					logrus.Warnf("连续失败 %d 次，提前返回已提取的 %d 个话题", consecutiveErrors, len(topicSet))
					return e.buildResult(topicSet), nil
				}
				continue
			}

			// 重置连续错误计数
			consecutiveErrors = 0

			// 提取话题
			topics := extractTopicsFromDesc(detail.Note.Desc)
			for _, topic := range topics {
				topicSet[topic] = true
			}

			logrus.Infof("✓ 从卡片 %s 提取到 %d 个话题 (总计: %d 个唯一话题)", feed.ID, len(topics), len(topicSet))

			// 拟人化延迟
			if processedCount < limit {
				delay := time.Duration(1000+rand.Intn(3000)) * time.Millisecond
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return e.buildResult(topicSet), nil
				}
			}
		}

		// 4. 如果本次没有处理新卡片，说明需要滚动加载更多
		if newFeedsProcessed == 0 && processedCount < limit {
			// 检查是否停滞
			if currentCount == lastFeedCount {
				stagnantChecks++
				if stagnantChecks >= 10 {
					logrus.Info("卡片数量停滞超过10次，可能已加载完所有内容")
					break
				}
			} else {
				lastFeedCount = currentCount
				stagnantChecks = 0
			}

			// 检查是否到底
			isAtBottom, _ := checkSearchBottom(page)
			if isAtBottom {
				logrus.Info("已到达页面底部")
				break
			}

			// 滚动加载更多
			logrus.Infof("滚动加载更多卡片...")
			if err := scrollSearchPage(page); err != nil {
				logrus.Warnf("滚动失败: %v", err)
			}

			// 滚动后等待
			delay := time.Duration(1000+rand.Intn(3000)) * time.Millisecond
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return e.buildResult(topicSet), nil
			}
		}
	}

	return e.buildResult(topicSet), nil
}

// buildResult 构建返回结果
func (e *ExtractTopicsAction) buildResult(topicSet map[string]bool) *TopicExtractionResult {
	topics := make([]TopicItem, 0, len(topicSet))
	for topic := range topicSet {
		topics = append(topics, TopicItem{Topic: topic})
	}

	logrus.Infof("提取完成，共提取到 %d 个唯一话题", len(topics))

	return &TopicExtractionResult{
		Topics: topics,
		Total:  len(topics),
	}
}

// extractTopicsFromDesc 从描述文本中提取话题
// 格式: #话题名[话题]#
// 示例: "今天天气不错 #周末出游[话题]# #美食探店[话题]#" -> ["周末出游", "美食探店"]
func extractTopicsFromDesc(desc string) []string {
	// 使用预编译的正则匹配 #xxx[话题]# 格式
	matches := topicRegex.FindAllStringSubmatch(desc, -1)

	topics := make([]string, 0, len(matches))
	for _, match := range matches {
		if len(match) > 1 {
			topic := strings.TrimSpace(match[1])
			if topic != "" {
				topics = append(topics, topic)
			}
		}
	}

	return topics
}
