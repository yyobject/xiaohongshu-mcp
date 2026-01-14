package xiaohongshu

import (
	"context"
	"fmt"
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

// ExtractTopics 从搜索结果中提取话题（支持滚动获取大量卡片）
// keyword: 搜索关键词
// limit: 限制处理的卡片数量，支持大数量（如100+）
func (e *ExtractTopicsAction) ExtractTopics(ctx context.Context, keyword string, limit int) (*TopicExtractionResult, error) {
	logrus.Infof("开始提取话题: keyword=%s, limit=%d", keyword, limit)

	// 1. 使用滚动搜索获取指定数量的feeds
	feeds, err := e.searchWithScrollAction.SearchWithLimit(ctx, keyword, limit)
	if err != nil {
		return nil, fmt.Errorf("搜索失败: %w", err)
	}

	if len(feeds) == 0 {
		logrus.Info("搜索结果为空")
		return &TopicExtractionResult{
			Topics: []TopicItem{},
			Total:  0,
		}, nil
	}

	logrus.Infof("获取到 %d 个卡片，准备提取话题", len(feeds))

	// 2. 遍历获取详情并提取话题
	topicSet := make(map[string]bool) // 使用map去重
	processedCount := 0
	errorCount := 0

	for i, feed := range feeds {
		// 检查 context 是否已取消
		select {
		case <-ctx.Done():
			logrus.Warnf("操作被取消或超时，已处理 %d/%d 个卡片，提取到 %d 个话题", processedCount, len(feeds), len(topicSet))
			// 返回已经提取到的话题，而不是报错
			topics := make([]TopicItem, 0, len(topicSet))
			for topic := range topicSet {
				topics = append(topics, TopicItem{Topic: topic})
			}
			return &TopicExtractionResult{
				Topics: topics,
				Total:  len(topics),
			}, nil
		default:
			// 继续处理
		}

		logrus.Infof("处理第 %d/%d 个卡片: ID=%s (已提取话题数: %d)", i+1, len(feeds), feed.ID, len(topicSet))

		// 获取feed详情
		detail, err := e.feedDetailAction.GetFeedDetail(ctx, feed.ID, feed.XsecToken, false, DefaultCommentLoadConfig())
		if err != nil {
			errorCount++
			logrus.Warnf("获取卡片详情失败 (ID=%s): %v，跳过 (失败 %d 次)", feed.ID, err, errorCount)

			// 如果连续失败过多，可能是网络问题，提前返回已有结果
			if errorCount >= 5 && i > 10 {
				logrus.Warnf("连续失败次数过多，提前返回已提取的 %d 个话题", len(topicSet))
				topics := make([]TopicItem, 0, len(topicSet))
				for topic := range topicSet {
					topics = append(topics, TopicItem{Topic: topic})
				}
				return &TopicExtractionResult{
					Topics: topics,
					Total:  len(topics),
				}, nil
			}
			continue
		}

		processedCount++

		// 提取desc中的话题
		topics := extractTopicsFromDesc(detail.Note.Desc)
		for _, topic := range topics {
			topicSet[topic] = true
		}

		logrus.Infof("✓ 从卡片 %s 提取到 %d 个话题 (总计: %d 个唯一话题)", feed.ID, len(topics), len(topicSet))

		// 拟人化延迟：不是最后一个卡片时添加随机延迟
		if i < len(feeds)-1 {
			delay := time.Duration(1000+rand.Intn(3000)) * time.Millisecond // 1-4秒随机延迟
			logrus.Debugf("等待 %.2f 秒后继续...", delay.Seconds())

			// 使用可取消的 sleep
			select {
			case <-time.After(delay):
				// 正常延迟完成
			case <-ctx.Done():
				// 延迟期间被取消，返回已有结果
				logrus.Warnf("延迟期间被取消，返回已提取的 %d 个话题", len(topicSet))
				topics := make([]TopicItem, 0, len(topicSet))
				for topic := range topicSet {
					topics = append(topics, TopicItem{Topic: topic})
				}
				return &TopicExtractionResult{
					Topics: topics,
					Total:  len(topics),
				}, nil
			}
		}
	}

	// 3. 转换为列表
	topics := make([]TopicItem, 0, len(topicSet))
	for topic := range topicSet {
		topics = append(topics, TopicItem{Topic: topic})
	}

	logrus.Infof("提取完成，共提取到 %d 个唯一话题", len(topics))

	return &TopicExtractionResult{
		Topics: topics,
		Total:  len(topics),
	}, nil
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
