// tdl-msgproce - Telegram Bot 接口和命令处理
//
// 日志输出规范：
// - 使用 fmt.Printf() 输出用户可见的日志信息
// - 调试日志使用 // fmt.Printf() 注释格式
// - 不使用 zap 日志库

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// ForwardTask 转发任务
type ForwardTask struct {
	ID            int
	Link          string
	Type          string // telegram_forward 或 twitter_download
	Caption       string // Twitter 上传时使用的标签 caption
	Album         bool   // 是否合集转发（链接后带 -a 标记时为 true）
	UserID        int64
	Status        string   // pending, running, completed, cancelled, failed
	Progress      int      // 当前阶段 0-100 进度百分比
	Stage         string   // Twitter: 下载中或上传中
	ProgressLines []string // 最近的进度输出行（用于调试）
	Error         string
	Cancelled     bool
	CancelMutex   sync.Mutex
	ProgressMutex sync.Mutex
}

// BatchTask 批量任务
type BatchTask struct {
	BatchID   int
	UserID    int64
	Tasks     []*ForwardTask
	StatusMsg *tgbotapi.Message
	Cancel    context.CancelFunc
	StartTime time.Time
}

// TaskManager 任务管理器
type TaskManager struct {
	mu           sync.RWMutex
	batches      map[int64]map[int]*BatchTask // userID -> batchID -> batch
	batchCounter map[int64]int                // userID -> batch counter
	taskCounter  map[int64]int                // userID -> task counter
}

func NewTaskManager() *TaskManager {
	return &TaskManager{
		batches:      make(map[int64]map[int]*BatchTask),
		batchCounter: make(map[int64]int),
		taskCounter:  make(map[int64]int),
	}
}

func (tm *TaskManager) AddBatch(batch *BatchTask) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.batches[batch.UserID] == nil {
		tm.batches[batch.UserID] = make(map[int]*BatchTask)
	}
	tm.batches[batch.UserID][batch.BatchID] = batch
}

func (tm *TaskManager) RemoveBatch(userID int64, batchID int) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.batches[userID] != nil {
		delete(tm.batches[userID], batchID)
	}
}

func (tm *TaskManager) CancelBatch(userID int64, batchID int) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	if tm.batches[userID] == nil {
		return false
	}

	batch, ok := tm.batches[userID][batchID]
	if !ok {
		return false
	}

	// 取消所有任务
	for _, task := range batch.Tasks {
		task.CancelMutex.Lock()
		if !task.Cancelled {
			task.Cancelled = true
			task.Status = "cancelled"
		}
		task.CancelMutex.Unlock()
	}

	// 取消批次的 context
	if batch.Cancel != nil {
		batch.Cancel()
	}

	return true
}

func (tm *TaskManager) GetNextBatchID(userID int64) int {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	tm.batchCounter[userID]++
	return tm.batchCounter[userID]
}

func (tm *TaskManager) GetNextTaskID(userID int64) int {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	tm.taskCounter[userID]++
	return tm.taskCounter[userID]
}

func (tm *TaskManager) GetBatch(userID int64, batchID int) *BatchTask {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	if tm.batches[userID] == nil {
		return nil
	}
	return tm.batches[userID][batchID]
}

// StartTelegramBot 启动 Telegram Bot
func (p *MessageProcessor) StartTelegramBot(ctx context.Context) error {
	bot, err := tgbotapi.NewBotAPI(p.config.Bot.Token)
	if err != nil {
		return fmt.Errorf("创建 Bot 失败: %w", err)
	}

	bot.Debug = false
	fmt.Printf("✅ Bot 已授权: @%s\n", bot.Self.UserName)

	// 注册 Bot 命令菜单（客户端输入 / 时展示）
	p.registerBotCommands(bot)

	// 创建任务管理器
	taskManager := NewTaskManager()

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	updates := bot.GetUpdatesChan(u)

	fmt.Println("🎧 Bot 开始监听用户消息...")

	for {
		select {
		case <-ctx.Done():
			return nil
		case update := <-updates:
			// 处理回调查询（按钮点击）
			if update.CallbackQuery != nil {
				go p.handleCallbackQuery(ctx, bot, taskManager, update.CallbackQuery)
				continue
			}

			if update.Message == nil {
				continue
			}

			// 检查用户权限
			if !p.isUserAllowed(update.Message.From.ID) {
				continue
			}

			// 处理文档文件（JSON 文件）
			if update.Message.Document != nil {
				go p.handleDocumentMessage(ctx, bot, taskManager, update.Message)
				continue
			}

			// 处理消息
			go p.handleBotMessage(ctx, bot, taskManager, update.Message)
		}
	}
}

// isUserAllowed 检查用户是否有权限
func (p *MessageProcessor) isUserAllowed(userID int64) bool {
	if len(p.config.Bot.AllowedUsers) == 0 {
		return true // 没有限制，所有用户都可以使用
	}

	for _, id := range p.config.Bot.AllowedUsers {
		if id == userID {
			return true
		}
	}
	return false
}

// handleBotMessage 处理 Bot 消息
func (p *MessageProcessor) handleBotMessage(ctx context.Context, bot *tgbotapi.BotAPI, taskManager *TaskManager, msg *tgbotapi.Message) {
	text := msg.Text

	// 常驻键盘按钮：文本映射为对应命令，复用下方命令分支
	text = resolveMenuButton(text)

	// 处理命令
	if strings.HasPrefix(text, "/start") {
		p.sendBotReplyWithKeyboard(bot, msg.Chat.ID, msg.MessageID,
			"👋 欢迎使用 tdl-msgproce Bot！\n\n"+
				"📌 功能：\n"+
				"• 发送 Telegram 链接进行转发\n"+
				"• 发送 Twitter/X 状态链接下载并上传\n"+
				"• 直接发送 JSON 文件进行批量转发\n"+
				"• 发送订阅链接添加到监听\n\n"+
				"🔗 支持格式:\n"+
				"• https://t.me/channel/123\n"+
				"• 合集转发: 链接后加 -a，如 https://t.me/channel/123 -a\n"+
				"• @channel_username\n"+
				"• 📄 目标ID.json\n"+
				"• 订阅链接 (http/https)\n"+
				"• 多个链接（空格或换行分隔）\n\n"+
				"💡 下方按钮可一键执行常用命令", mainMenuKeyboard())
		return
	}

	if strings.HasPrefix(text, "/help") {
		p.sendBotReply(bot, msg.Chat.ID, msg.MessageID,
			"📖 使用帮助:\n\n"+
				"1️⃣ 转发消息\n"+
				"   • 🔥 直接发送 JSON 文件（文件名=目标ID）\n"+
				"   • 例如：123456789.json 转发到 123456789\n"+
				"   • 发送 Telegram 链接进行转发\n"+
				"   • 发送 Twitter/X 状态链接下载并上传\n"+
				"   • 支持批量转发（一次发送多个链接）\n"+
				fmt.Sprintf("   • 默认目标: %d\n", p.config.Bot.ForwardTarget)+
				fmt.Sprintf("   • 转发模式: %s\n\n", p.config.Bot.ForwardMode)+
				"2️⃣ 添加订阅\n"+
				"   • 发送订阅链接 (http/https 格式)\n"+
				"   • 自动添加到监听系统\n\n"+
				"3️⃣ 查看状态\n"+
				"   • 使用 /status 查看运行状态\n\n"+
				"4️⃣ 备份配置\n"+
				"   • 使用 /backup 打包 tdl 配置文件（含登录会话）\n"+
				"   • 按目录结构压缩为 tar.gz 并发送给你\n\n"+
				"💡 提示：文件名即为转发目标，发送JSON文件后会自动验证和清理无效消息！")
		return
	}

	if strings.HasPrefix(text, "/status") {
		status := fmt.Sprintf("📊 运行状态:\n\n"+
			"✅ Bot: 运行中\n"+
			"📝 处理消息: %d\n"+
			"🔄 转发次数: %d\n"+
			"🎯 转发目标: %d",
			p.messageCount, p.forwardCount, p.config.Bot.ForwardTarget)
		p.sendBotReply(bot, msg.Chat.ID, msg.MessageID, status)
		return
	}

	if strings.HasPrefix(text, "/backup") {
		p.handleBackupCommand(ctx, bot, msg)
		return
	}

	// 先提取并去重 Telegram/Twitter 任务链接，避免通用 HTTPS 解析将 X 链接当成订阅链接。
	linkTasks := extractTelegramLinkTasks(text)
	twitterLinks := extractTwitterLinks(text)
	for _, link := range twitterLinks {
		linkTasks = append(linkTasks, botLinkTask{Link: link})
	}
	linkTasks = uniqueBotLinkTasks(linkTasks)

	// 同一条 Bot 消息可以同时包含订阅链接和 Twitter/X 链接；订阅仍按原流程提交，Twitter 进入下载任务。
	allLinks := p.ExtractAllLinks(text)
	nonTgTwitterLinks := make([]string, 0, len(allLinks))
	for _, link := range allLinks {
		if strings.Contains(strings.ToLower(link), "t.me/") || len(extractTwitterLinks(link)) > 0 {
			continue
		}
		nonTgTwitterLinks = append(nonTgTwitterLinks, link)
	}
	if len(nonTgTwitterLinks) > 0 {
		p.handleSubscriptionLinks(ctx, bot, msg, uniqueBotLinks(nonTgTwitterLinks))
	}

	if len(linkTasks) == 0 {
		// 节点/订阅链接已经交给现有 monitor 链路处理，不能再落入转发链接的无效提示。
		if len(nonTgTwitterLinks) > 0 {
			return
		}
		p.sendBotReply(bot, msg.Chat.ID, msg.MessageID,
			"❌ 未找到有效链接\n\n"+
				"请发送以下格式:\n"+
				"• Telegram 转发链接: https://t.me/channel/123\n"+
				"• Twitter 下载链接: https://x.com/user/status/123\n"+
				"• 频道用户名: @channel_username\n"+
				"• 订阅链接: http/https 格式\n"+
				"• 节点链接: 使用 config.yaml 中 monitor.filters.ss 配置的协议\n\n"+
				"💡 批量转发请直接发送 JSON 文件")
		return
	}

	// 创建批量任务
	batchID := taskManager.GetNextBatchID(msg.From.ID)
	tasks := make([]*ForwardTask, 0, len(linkTasks))
	caption := extractHashtagCaption(text)
	for _, lt := range linkTasks {
		link := lt.Link
		taskID := taskManager.GetNextTaskID(msg.From.ID)
		taskType := "telegram_forward"
		taskCaption := ""
		if len(extractTwitterLinks(link)) > 0 {
			taskType = "twitter_download"
			taskCaption = caption
		}
		task := &ForwardTask{
			ID:        taskID,
			Link:      link,
			Type:      taskType,
			Caption:   taskCaption,
			Album:     lt.Album,
			UserID:    msg.From.ID,
			Status:    "pending",
			Cancelled: false,
		}
		tasks = append(tasks, task)
	}

	// 创建取消按钮
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🛑 终止所有任务", fmt.Sprintf("cancel_batch_%d_%d", msg.From.ID, batchID)),
		),
	)

	// 发送汇总状态消息
	statusText := p.buildBatchStatusText(batchID, tasks)
	statusMsg := p.sendBotMessageWithKeyboard(bot, msg.Chat.ID, statusText, keyboard)
	if statusMsg == nil {
		return
	}

	// 创建可取消的 context
	batchCtx, cancel := context.WithCancel(ctx)

	// 创建批量任务
	batch := &BatchTask{
		BatchID:   batchID,
		UserID:    msg.From.ID,
		Tasks:     tasks,
		StatusMsg: statusMsg,
		Cancel:    cancel,
		StartTime: time.Now(),
	}

	// 添加到任务管理器
	taskManager.AddBatch(batch)

	// 异步执行批量转发
	go p.executeBatchTasks(batchCtx, bot, taskManager, batch)
}

// sendBotReply 发送回复消息
func (p *MessageProcessor) sendBotReply(bot *tgbotapi.BotAPI, chatID int64, replyToID int, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ReplyToMessageID = replyToID
	bot.Send(msg)
}

// sendBotMessage 发送消息
func (p *MessageProcessor) sendBotMessage(bot *tgbotapi.BotAPI, chatID int64, text string) *tgbotapi.Message {
	msg := tgbotapi.NewMessage(chatID, text)
	sent, err := bot.Send(msg)
	if err != nil {
		log.Printf("发送消息失败: %v", err)
		return nil
	}
	return &sent
}

// updateBotMessage 更新消息
func (p *MessageProcessor) updateBotMessage(bot *tgbotapi.BotAPI, chatID int64, messageID int, text string) {
	edit := tgbotapi.NewEditMessageText(chatID, messageID, text)
	bot.Send(edit)
}

// addNodesBatchToAPI 批量添加节点到 API
func (p *MessageProcessor) addNodesBatchToAPI(nodes []string) (bool, *SubscriptionResponse) {
	if !p.config.Monitor.Enabled || p.config.Monitor.SubscriptionAPI.AddURL == "" {
		return false, nil
	}

	if len(nodes) == 0 {
		return false, nil
	}

	apiURL := p.config.Monitor.SubscriptionAPI.AddURL

	// 将多个节点用\n连接
	batchSS := strings.Join(nodes, "\n")

	reqBody := SubscriptionRequest{
		SS:   batchSS,
		Test: true,
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		fmt.Printf("❌ JSON 序列化失败: %v\n", err)
		return false, nil
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		fmt.Printf("❌ 创建请求失败: %v\n", err)
		return false, nil
	}

	req.Header.Set("X-API-Key", p.config.Monitor.SubscriptionAPI.ApiKey)
	req.Header.Set("Content-Type", "application/json")

	fmt.Printf("✅ 发送批量节点请求到 %s，共 %d 个节点\n", apiURL, len(nodes))

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("❌ 批量节点 API 请求失败: %v\n", err)
		return false, nil
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Printf("❌ 读取响应失败: %v\n", err)
		return false, nil
	}

	// 记录原始响应（用于调试）
	// fmt.Printf("[DEBUG] API 响应 (status=%d, body=%s)\n", resp.StatusCode, string(body))

	var response SubscriptionResponse
	if err := json.Unmarshal(body, &response); err != nil {
		// fmt.Printf("[DEBUG] 解析响应失败 (error=%v, body=%s, status=%d)\n", err, string(body), resp.StatusCode)

		// 如果是 200 状态码但解析失败，可能是纯文本响应
		if resp.StatusCode == 200 {
			return true, nil
		}
		return false, nil
	}

	if resp.StatusCode == 200 || resp.StatusCode == 409 {
		// 记录日志
		if response.TestedNodes != nil {
			fmt.Printf("✅ 批量节点检测完成 (count=%d, tested=%d, duration=%s)\n", len(nodes), *response.TestedNodes, response.Duration)
		} else {
			fmt.Printf("✅ 批量节点添加成功 (count=%d)\n", len(nodes))
		}
		return true, &response
	}

	// 处理检测失败的情况
	if resp.StatusCode == 400 && response.TestedNodes != nil {
		fmt.Printf("❌ 批量节点检测失败 (count=%d, tested=%d, duration=%s)\n", len(nodes), *response.TestedNodes, response.Duration)
		return false, &response
	}

	// 其他错误：保留 HTTP 错误上下文，交由 Bot 展示。
	if response.Error == "" {
		response.Error = fmt.Sprintf("节点 API 返回 HTTP %d", resp.StatusCode)
	}
	fmt.Printf("❌ 批量节点提交失败: %s\n", response.Error)
	return false, &response
}

// handleSubscriptionLinks 处理多个订阅/节点链接
func (p *MessageProcessor) handleSubscriptionLinks(ctx context.Context, bot *tgbotapi.BotAPI, msg *tgbotapi.Message, links []string) {
	// 发送处理中消息
	statusMsg := p.sendBotMessage(bot, msg.Chat.ID, fmt.Sprintf("⏳ 正在处理 %d 个链接...", len(links)))
	if statusMsg == nil {
		return
	}

	// 分组：订阅和节点
	var subscriptions []string
	var nodes []string

	for _, link := range links {
		if p.IsProxyNode(link) {
			nodes = append(nodes, link)
		} else {
			subscriptions = append(subscriptions, link)
		}
	}

	// 合并结果统计
	var allResponses []*SubscriptionResponse
	var totalDurationSeconds float64
	var successMessages []string
	var errorMessages []string

	// 处理订阅（逐个提交）
	for _, subLink := range subscriptions {
		fmt.Printf("✅ 检测到订阅: %s\n", subLink)
		success, responseMsg := p.addSubscriptionToAPI(subLink, false)

		if success {
			fmt.Printf("✅ 订阅添加成功: %s\n", subLink)
			successMessages = append(successMessages, responseMsg)
		} else {
			fmt.Printf("❌ 订阅添加失败: %s - %s\n", subLink, responseMsg)
			errorMessages = append(errorMessages, responseMsg)
		}

		// 解析响应统计信息
		if strings.Contains(responseMsg, "📊") {
			var resp SubscriptionResponse
			// 从消息中提取统计数据
			lines := strings.Split(responseMsg, "\n")
			for _, line := range lines {
				if strings.Contains(line, "📊 检测:") {
					var tested int
					fmt.Sscanf(line, "📊 检测: %d个节点", &tested)
					resp.TestedNodes = &tested
				} else if strings.Contains(line, "✅ 通过:") {
					var passed int
					fmt.Sscanf(line, "✅ 通过: %d个", &passed)
					resp.PassedNodes = &passed
				} else if strings.Contains(line, "❌ 失败:") {
					var failed int
					fmt.Sscanf(line, "❌ 失败: %d个", &failed)
					resp.FailedNodes = &failed
				} else if strings.Contains(line, "➕ 添加:") {
					var added int
					fmt.Sscanf(line, "➕ 添加: %d个", &added)
					resp.AddedNodes = &added
				} else if strings.Contains(line, "⏱") {
					idx := strings.Index(line, ":")
					if idx > 0 {
						resp.Duration = strings.TrimSpace(line[idx+1:])
						// 解析耗时（假设格式为 "1.23s" 或 "123ms"）
						if strings.HasSuffix(resp.Duration, "s") {
							var sec float64
							fmt.Sscanf(resp.Duration, "%fs", &sec)
							totalDurationSeconds += sec
						} else if strings.HasSuffix(resp.Duration, "ms") {
							var ms float64
							fmt.Sscanf(resp.Duration, "%fms", &ms)
							totalDurationSeconds += ms / 1000
						}
					}
				}
			}
			if resp.TestedNodes != nil {
				allResponses = append(allResponses, &resp)
			}
		}
	}

	// 处理节点（批量提交）
	if len(nodes) > 0 {
		fmt.Printf("✅ 检测到%d个节点，准备批量提交\n", len(nodes))
		success, resp := p.addNodesBatchToAPI(nodes)

		if success {
			fmt.Printf("✅ 批量节点添加成功: %d个\n", len(nodes))
		} else {
			fmt.Printf("❌ 批量节点添加失败: %d个\n", len(nodes))
			if resp != nil {
				errMsg := resp.Error
				if errMsg == "" {
					errMsg = resp.Message
				}
				if errMsg != "" {
					errorMessages = append(errorMessages, fmt.Sprintf("❌ 节点处理失败: %s", errMsg))
				} else if resp.TestedNodes == nil {
					errorMessages = append(errorMessages, "❌ 节点处理失败：节点 API 未返回检测结果")
				}
			} else {
				errorMessages = append(errorMessages, "❌ 节点处理失败：无法连接节点 API 或 API 返回了无效响应")
			}
		}

		if resp != nil && resp.TestedNodes != nil {
			allResponses = append(allResponses, resp)
			// 解析耗时
			if resp.Duration != "" {
				if strings.HasSuffix(resp.Duration, "s") {
					var sec float64
					fmt.Sscanf(resp.Duration, "%fs", &sec)
					totalDurationSeconds += sec
				} else if strings.HasSuffix(resp.Duration, "ms") {
					var ms float64
					fmt.Sscanf(resp.Duration, "%fms", &ms)
					totalDurationSeconds += ms / 1000
				}
			}
		}
	}

	// 构造最终消息
	var finalMsg string
	if len(allResponses) > 0 {
		// 合并统计数据
		var totalStats struct {
			TestedNodes int
			PassedNodes int
			FailedNodes int
			AddedNodes  int
		}

		for _, resp := range allResponses {
			if resp.TestedNodes != nil {
				totalStats.TestedNodes += *resp.TestedNodes
			}
			if resp.PassedNodes != nil {
				totalStats.PassedNodes += *resp.PassedNodes
			}
			if resp.FailedNodes != nil {
				totalStats.FailedNodes += *resp.FailedNodes
			}
			if resp.AddedNodes != nil {
				totalStats.AddedNodes += *resp.AddedNodes
			}
		}

		// 生成汇总消息
		finalMsg = "✅检测完成\n"
		finalMsg += fmt.Sprintf("📊 检测: %d个节点\n", totalStats.TestedNodes)
		finalMsg += fmt.Sprintf("✅ 通过: %d个\n", totalStats.PassedNodes)
		finalMsg += fmt.Sprintf("❌ 失败: %d个\n", totalStats.FailedNodes)
		finalMsg += fmt.Sprintf("➕ 添加: %d个\n", totalStats.AddedNodes)
		if totalDurationSeconds > 0 {
			finalMsg += fmt.Sprintf("⏱ 耗时: %.2fs", totalDurationSeconds)
		}
	} else if len(successMessages) > 0 || len(errorMessages) > 0 {
		// 没有统计信息但有响应消息
		if len(successMessages) > 0 {
			finalMsg = strings.Join(successMessages, "\n")
		}
		if len(errorMessages) > 0 {
			if finalMsg != "" {
				finalMsg += "\n\n"
			}
			finalMsg += strings.Join(errorMessages, "\n")
		}
	} else {
		// 完全没有响应信息
		finalMsg = "❌ 处理失败\n\n可能原因：\n1. API配置错误，请检查config.yaml\n2. 网络连接问题\n3. 订阅链接格式不正确"
	}

	// 更新状态消息
	p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, finalMsg)
}

func uniqueBotLinks(links []string) []string {
	seen := make(map[string]struct{}, len(links))
	result := make([]string, 0, len(links))
	for _, link := range links {
		if _, exists := seen[link]; exists {
			continue
		}
		seen[link] = struct{}{}
		result = append(result, link)
	}
	return result
}

// botLinkTask Bot 消息中提取出的单个链接任务
type botLinkTask struct {
	Link  string
	Album bool // 链接后带 -a 标记时为 true，表示合集转发
}

// extractTelegramLinkTasks 按行提取 Telegram 链接；链接后紧跟独立的 -a 标记时该链接按合集转发
// 例：t.me/a/11 -a 转合集，同消息内其他未带 -a 的链接仍转单条，互不影响
func extractTelegramLinkTasks(text string) []botLinkTask {
	var tasks []botLinkTask
	for _, line := range strings.Split(text, "\n") {
		parts := strings.Fields(line)
		for i, part := range parts {
			isLink := strings.Contains(part, "t.me/") || (strings.HasPrefix(part, "@") && len(part) > 1)
			if !isLink {
				continue
			}
			album := i+1 < len(parts) && parts[i+1] == "-a"
			tasks = append(tasks, botLinkTask{Link: part, Album: album})
		}
	}
	return tasks
}

// uniqueBotLinkTasks 按链接去重（保持顺序）；同一链接带与不带 -a 各出现一次时合集胜出
func uniqueBotLinkTasks(tasks []botLinkTask) []botLinkTask {
	index := make(map[string]int, len(tasks))
	result := make([]botLinkTask, 0, len(tasks))
	for _, t := range tasks {
		if i, exists := index[t.Link]; exists {
			if t.Album {
				result[i].Album = true
			}
			continue
		}
		index[t.Link] = len(result)
		result = append(result, t)
	}
	return result
}

// SubscriptionRequest 订阅或节点请求结构
type SubscriptionRequest struct {
	SubURL string `json:"sub_url,omitempty"`
	SS     string `json:"ss,omitempty"`
	Test   bool   `json:"test"`
}

// shortNetErr 网络错误 -> 简短中文原因，用于用户可见报错
func shortNetErr(err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return "连接超时"
	case strings.Contains(msg, "connection refused"):
		return "连接被拒绝"
	case strings.Contains(msg, "no such host") || strings.Contains(msg, "dns"):
		return "域名解析失败"
	case strings.Contains(msg, "tls") || strings.Contains(msg, "certificate"):
		return "TLS 握手失败"
	default:
		return "网络异常"
	}
}

// addSubscriptionToAPI 添加订阅或节点到 API
func (p *MessageProcessor) addSubscriptionToAPI(link string, isNode bool) (bool, string) {
	if !p.config.Monitor.Enabled || p.config.Monitor.SubscriptionAPI.AddURL == "" {
		return false, "❌ 订阅 API 未配置"
	}

	apiURL := p.config.Monitor.SubscriptionAPI.AddURL

	var reqBody SubscriptionRequest
	if isNode {
		reqBody.SS = link
	} else {
		reqBody.SubURL = link
	}
	reqBody.Test = true

	linkType := "订阅"
	if isNode {
		linkType = "节点"
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		fmt.Printf("❌ JSON 序列化失败: %v\n", err)
		return false, fmt.Sprintf("❌ Bot 内部错误：请求构造失败：%v", err)
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		fmt.Printf("❌ 创建请求失败: %v\n", err)
		return false, fmt.Sprintf("❌ Bot 内部错误：请求构造失败：%v", err)
	}

	req.Header.Set("X-API-Key", p.config.Monitor.SubscriptionAPI.ApiKey)
	req.Header.Set("Content-Type", "application/json")

	// fmt.Printf("[DEBUG] 发送%s请求到 %s\n", linkType, apiURL)

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("❌ %s API 请求失败: %v\n", linkType, err)
		return false, fmt.Sprintf("❌ 无法连接到订阅 API 服务器\n🔍 原因：%s\n💡 订阅链接本身没问题，请检查 API 服务状态", shortNetErr(err))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Printf("❌ 读取响应失败: %v\n", err)
		return false, fmt.Sprintf("❌ API 响应读取失败：%v", err)
	}

	// 记录原始响应（用于调试）
	// fmt.Printf("[DEBUG] API 响应 (status=%d, body=%s)\n", resp.StatusCode, string(body))

	var response SubscriptionResponse
	if err := json.Unmarshal(body, &response); err != nil {
		// fmt.Printf("[DEBUG] 解析响应失败 (error=%v, body=%s, status=%d)\n", err, string(body), resp.StatusCode)

		// 如果是 200 状态码但解析失败，可能是纯文本响应
		if resp.StatusCode == 200 {
			return true, fmt.Sprintf("✅ %s添加成功", linkType)
		}
		return false, "❌ API 返回了无法解析的响应"
	}

	if resp.StatusCode == 200 {
		// 检查是否为检测模式响应
		if response.TestedNodes != nil {
			// 检测模式响应 - 判断是否有节点被添加
			var msg string
			var success bool

			// 判断是否有节点被成功添加
			if response.AddedNodes != nil && *response.AddedNodes > 0 {
				// 成功情况：有节点被添加
				success = true
				if isNode {
					msg = "✅ 节点检测并添加成功\n"
				} else {
					msg = "✅ 订阅检测并添加成功\n"
				}
			} else {
				// 失败情况：没有节点被添加
				success = false
				// 使用 API 返回的错误信息，如果没有则使用默认消息
				if response.Error != "" {
					msg = fmt.Sprintf("❌ %s\n", response.Error)
				} else if isNode {
					msg = "❌ 节点检测失败，未添加任何节点\n"
				} else {
					msg = "❌ 订阅检测失败，未添加任何节点\n"
				}
			}

			// 添加统计信息（成功和失败都显示）
			msg += fmt.Sprintf("📊 检测: %d个节点\n", *response.TestedNodes)
			if response.PassedNodes != nil {
				msg += fmt.Sprintf("✅ 通过: %d个\n", *response.PassedNodes)
			}
			if response.FailedNodes != nil {
				msg += fmt.Sprintf("❌ 失败: %d个\n", *response.FailedNodes)
			}
			if response.AddedNodes != nil {
				msg += fmt.Sprintf("➕ 添加: %d个\n", *response.AddedNodes)
			}
			if response.Duration != "" {
				msg += fmt.Sprintf("⏱ 耗时: %s", response.Duration)
			}
			if response.Timeout != nil && *response.Timeout && response.Warning != "" {
				msg += "\n⚠️ " + response.Warning
			}

			// 记录日志
			if success {
				fmt.Printf("✅ %s检测并添加成功 (link=%s, tested=%d, duration=%s)\n", linkType, link, *response.TestedNodes, response.Duration)
			} else {
				fmt.Printf("⚠️  %s检测失败，未添加节点 (link=%s, tested=%d, duration=%s)\n", linkType, link, *response.TestedNodes, response.Duration)
			}

			return success, msg
		} else {
			// 普通模式响应
			successMsg := response.Message
			if successMsg == "" {
				successMsg = fmt.Sprintf("%s添加成功", linkType)
			}
			fmt.Printf("✅ %s添加成功: %s - %s\n", linkType, link, successMsg)
			return true, fmt.Sprintf("✅ %s", successMsg)
		}
	}

	// 处理检测失败的情况（400状态码但包含检测统计信息）
	if resp.StatusCode == 400 && response.TestedNodes != nil {
		// 检测模式响应 - 检测失败
		var msg string
		// 使用 API 返回的错误信息，如果没有则使用默认消息
		if response.Error != "" {
			msg = fmt.Sprintf("❌ %s\n", response.Error)
		} else if isNode {
			msg = "❌ 节点检测失败，未添加任何节点\n"
		} else {
			msg = "❌ 订阅检测失败，未添加任何节点\n"
		}

		// 添加统计信息
		msg += fmt.Sprintf("📊 检测: %d个节点\n", *response.TestedNodes)
		if response.PassedNodes != nil {
			msg += fmt.Sprintf("✅ 通过: %d个\n", *response.PassedNodes)
		}
		if response.FailedNodes != nil {
			msg += fmt.Sprintf("❌ 失败: %d个\n", *response.FailedNodes)
		}
		if response.AddedNodes != nil {
			msg += fmt.Sprintf("➕ 添加: %d个\n", *response.AddedNodes)
		}
		if response.Duration != "" {
			msg += fmt.Sprintf("⏱️ 耗时: %s", response.Duration)
		}
		if response.Timeout != nil && *response.Timeout && response.Warning != "" {
			msg += "\n⚠️ " + response.Warning
		}

		fmt.Printf("⚠️  %s检测失败，未添加节点 (link=%s, tested=%d, duration=%s)\n", linkType, link, *response.TestedNodes, response.Duration)

		return false, msg
	}

	// 处理重复订阅或节点（409 Conflict）
	if resp.StatusCode == 409 || resp.StatusCode == http.StatusConflict {
		errorMsg := response.Error
		if errorMsg == "" {
			if isNode {
				errorMsg = "节点已存在"
			} else {
				errorMsg = "该订阅链接已存在"
			}
		}
		// fmt.Printf("[DEBUG] %s已存在 (link=%s)\n", linkType, link)
		return false, fmt.Sprintf("⚠️ %s", errorMsg)
	}

	// 处理服务器错误（500+）
	if resp.StatusCode >= 500 {
		errorMsg := response.Error
		if errorMsg == "" {
			errorMsg = response.Message
		}
		if errorMsg == "" {
			errorMsg = fmt.Sprintf("服务器错误 (状态码: %d)", resp.StatusCode)
		}
		fmt.Printf("❌ %s服务器错误 (link=%s, status=%d, error=%s)\n", linkType, link, resp.StatusCode, errorMsg)
		return false, fmt.Sprintf("❌ %s", errorMsg)
	}

	// 其他错误
	errorMsg := response.Error
	if errorMsg == "" {
		errorMsg = response.Message
	}
	if errorMsg == "" {
		errorMsg = fmt.Sprintf("API 返回异常（状态码: %d）", resp.StatusCode)
	}

	// fmt.Printf("[DEBUG] %s添加失败: %s\n", linkType, errorMsg)
	return false, fmt.Sprintf("❌ %s", errorMsg)
}

// sendBotMessageWithKeyboard 发送带按钮的消息
func (p *MessageProcessor) sendBotMessageWithKeyboard(bot *tgbotapi.BotAPI, chatID int64, text string, keyboard tgbotapi.InlineKeyboardMarkup) *tgbotapi.Message {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ReplyMarkup = keyboard
	sent, err := bot.Send(msg)
	if err != nil {
		log.Printf("发送消息失败: %v", err)
		return nil
	}
	return &sent
}

// updateBotMessageWithKeyboard 更新消息和按钮
func (p *MessageProcessor) updateBotMessageWithKeyboard(bot *tgbotapi.BotAPI, chatID int64, messageID int, text string, keyboard tgbotapi.InlineKeyboardMarkup) {
	edit := tgbotapi.NewEditMessageText(chatID, messageID, text)
	edit.ReplyMarkup = &keyboard
	bot.Send(edit)
}

// buildBatchStatusText 构建批量任务状态文本
func (p *MessageProcessor) buildBatchStatusText(batchID int, tasks []*ForwardTask) string {
	var sb strings.Builder

	// 计算当前进度（哪个任务正在运行）
	var currentTaskIndex int
	var runningTask *ForwardTask
	for idx, t := range tasks {
		if t.Status == "running" {
			currentTaskIndex = idx + 1
			runningTask = t
			break
		}
	}

	if currentTaskIndex > 0 {
		sb.WriteString(fmt.Sprintf("📦 批次 #%d | 任务: %d/%d\n\n", batchID, currentTaskIndex, len(tasks)))
	} else {
		sb.WriteString(fmt.Sprintf("📦 批次 #%d (%d个任务)\n\n", batchID, len(tasks)))
	}

	for _, task := range tasks {
		var statusIcon string
		var statusText string
		var taskType string

		// 判断任务类型
		switch task.Type {
		case "twitter_download":
			taskType = "𝕏 Twitter"
		case "telegram_forward":
			taskType = "🔗 Telegram转发"
			if task.Album {
				taskType += "（合集）"
			}
		default:
			if strings.HasSuffix(task.Link, ".json") {
				taskType = "📁"
			} else {
				taskType = "🔗"
			}
		}

		switch task.Status {
		case "pending":
			statusIcon = "⏳"
			statusText = "待处理"
		case "running":
			statusIcon = "🔄"
			statusText = taskRunningStatus(task)
		case "completed":
			statusIcon = "✅"
			statusText = "已完成"
		case "cancelled":
			statusIcon = "❌"
			statusText = "已取消"
		case "failed":
			statusIcon = "⚠️"
			if task.Error != "" {
				statusText = task.Error
			} else {
				statusText = "失败"
			}
		default:
			statusIcon = "❓"
			statusText = "未知"
		}

		// 显示任务信息，文件路径只显示文件名
		displayLink := task.Link
		if strings.HasSuffix(task.Link, ".json") {
			// 提取文件名
			parts := strings.Split(task.Link, "/")
			if len(parts) > 0 {
				displayLink = parts[len(parts)-1]
			}
			// 如果是 Windows 路径
			parts = strings.Split(displayLink, "\\")
			if len(parts) > 0 {
				displayLink = parts[len(parts)-1]
			}
		}

		sb.WriteString(fmt.Sprintf("%s %s #%d [%s] %s\n", statusIcon, taskType, task.ID, statusText, displayLink))
	}

	// 如果有正在运行的文件任务，添加额外提示
	if runningTask != nil && strings.HasSuffix(runningTask.Link, ".json") {
		sb.WriteString("\n💡 大规模迁移进行中，请保持耐心...")
	}

	return sb.String()
}

// buildGroupedBatchStatusText 构建分组批次状态文本
// startIdx: 当前显示组的起始索引（包含）
// endIdx: 当前显示组的结束索引（不包含）
func (p *MessageProcessor) buildGroupedBatchStatusText(batchID int, allTasks []*ForwardTask, startIdx, endIdx int) string {
	var sb strings.Builder

	// 计算统计信息
	var completed, failed int
	for _, task := range allTasks {
		switch task.Status {
		case "completed":
			completed++
		case "failed":
			failed++
		}
	}

	// 标题：显示整体进度
	sb.WriteString(fmt.Sprintf("📦 批次 #%d | 总任务数量: %d/%d\n\n", batchID, completed+failed, len(allTasks)))

	// 显示当前组的任务（最多5个）
	currentGroupTasks := allTasks[startIdx:endIdx]
	for _, task := range currentGroupTasks {
		var statusIcon string
		var statusText string

		switch task.Status {
		case "pending":
			statusIcon = "⏸"
			statusText = "待处理"
		case "running":
			statusIcon = "🔄"
			statusText = taskRunningStatus(task)
		case "completed":
			statusIcon = "✅"
			statusText = "已完成"
		case "cancelled":
			statusIcon = "🚫"
			statusText = "已取消"
		case "failed":
			statusIcon = "❌"
			if task.Error != "" {
				statusText = fmt.Sprintf("失败: %s", task.Error)
			} else {
				statusText = "失败"
			}
		default:
			statusIcon = "❓"
			statusText = "未知"
		}

		// 显示任务信息
		sb.WriteString(fmt.Sprintf("🔗 %s #%d [%s] %s\n", statusIcon, task.ID, statusText, task.Link))
	}

	// 显示统计信息
	sb.WriteString(fmt.Sprintf("\n✅成功:%d | ❌失败:%d\n", completed, failed))

	return sb.String()
}

func taskRunningStatus(task *ForwardTask) string {
	if task.Type == "twitter_download" {
		stage := task.Stage
		if stage == "" {
			stage = "下载中"
		}
		return fmt.Sprintf("%s %d%%", stage, task.Progress)
	}
	return fmt.Sprintf("%s中 %d%%", taskTypeLabel(task.Type), task.Progress)
}

// buildBatchStatusText 构建批次状态文本（原有函数）
func (p *MessageProcessor) executeBatchTasksWithTarget(ctx context.Context, bot *tgbotapi.BotAPI, taskManager *TaskManager, batch *BatchTask, customTarget int64) {
	defer taskManager.RemoveBatch(batch.UserID, batch.BatchID)

	// 创建取消按钮
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🛑 终止所有任务", fmt.Sprintf("cancel_batch_%d_%d", batch.UserID, batch.BatchID)),
		),
	)

	// 逐个执行任务
	for i, task := range batch.Tasks {
		// 检查是否已取消
		task.CancelMutex.Lock()
		if task.Cancelled {
			task.CancelMutex.Unlock()
			break
		}
		task.CancelMutex.Unlock()

		// 更新任务状态为运行中
		task.Status = "running"
		task.Progress = 0
		if task.Type == "twitter_download" {
			task.Stage = "下载中"
		}
		statusText := p.buildBatchStatusText(batch.BatchID, batch.Tasks)
		p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)

		// 判断是否是文件任务（需要更长的更新间隔）
		isFileTask := strings.HasSuffix(task.Link, ".json")
		updateInterval := 1 * time.Second
		if isFileTask {
			// 文件任务使用更长的更新间隔，避免 Telegram API 限制
			updateInterval = 30 * time.Second
		}

		// 进度更新回调
		lastUpdate := time.Now()
		lastPercent := -1
		onProgress := func(percent int, line string) {
			// fmt.Printf("[DEBUG] 进度回调 (percent=%d, line=%s)\n", percent, line)
			task.Progress = percent
			if task.Type == "twitter_download" && task.Stage != "上传中" {
				if strings.Contains(line, "上传") {
					task.Stage = "上传中"
				} else {
					task.Stage = "下载中"
				}
			}

			// 只在进度变化时保存新行（避免重复）
			if percent != lastPercent {
				task.ProgressMutex.Lock()
				task.ProgressLines = append(task.ProgressLines, fmt.Sprintf("%d%% - %s", percent, line))
				if len(task.ProgressLines) > 5 {
					task.ProgressLines = task.ProgressLines[len(task.ProgressLines)-5:]
				}
				task.ProgressMutex.Unlock()
				lastPercent = percent
			}

			// 限制更新频率；关键阶段必须立即刷新，避免 tdl 上传期间长期显示 0%
			keyStage := percent <= 10 || percent == 15 || percent >= 50
			if keyStage || time.Since(lastUpdate) > updateInterval {
				lastUpdate = time.Now()
				// fmt.Printf("[DEBUG] 更新Bot消息 (taskID=%d, percent=%d)\n", task.ID, percent)
				statusText := p.buildBatchStatusText(batch.BatchID, batch.Tasks)
				p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)
			}
		}

		// 执行转发（传入进度回调和自定义目标）
		err := p.forwardFromLink(ctx, task.Link, &customTarget, onProgress, !task.Album, p.botSourceEdit(task.Link))

		// 检查context是否被取消
		if ctx.Err() == context.Canceled {
			task.Status = "cancelled"
			task.Error = "用户终止"
		} else if err != nil {
			task.Status = "failed"
			task.Error = err.Error()
			fmt.Printf("❌ %s失败 (taskID=%d, link=%s): %v\n", taskTypeLabel(task.Type), task.ID, task.Link, err)
		} else {
			task.Status = "completed"
			p.forwardCount++
			fmt.Printf("✅ %s成功 (taskID=%d, link=%s)\n", taskTypeLabel(task.Type), task.ID, task.Link)
		}

		// 更新状态显示
		statusText = p.buildBatchStatusText(batch.BatchID, batch.Tasks)

		// 如果是最后一个任务或有任务失败/取消，移除按钮
		if i == len(batch.Tasks)-1 || task.Status == "cancelled" {
			p.updateBotMessage(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText)
		} else {
			p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)
		}

		// 如果任务被取消，停止执行剩余任务
		if task.Status == "cancelled" {
			// 标记剩余任务为已取消
			for j := i + 1; j < len(batch.Tasks); j++ {
				batch.Tasks[j].Status = "cancelled"
				batch.Tasks[j].Error = "批次已终止"
			}
			break
		}

		// 任务间隔（避免频繁操作）
		if i < len(batch.Tasks)-1 {
			time.Sleep(1 * time.Second)
		}
	}

	// 最终状态统计
	var completed, failed, cancelled int
	for _, task := range batch.Tasks {
		switch task.Status {
		case "completed":
			completed++
		case "failed":
			failed++
		case "cancelled":
			cancelled++
		}
	}

	finalText := fmt.Sprintf("📦 批次 #%d 已完成\n\n"+
		"总计: %d个任务\n"+
		"✅ 成功: %d\n"+
		"⚠️ 失败: %d\n"+
		"❌ 取消: %d\n\n"+
		"耗时: %v",
		batch.BatchID,
		len(batch.Tasks),
		completed,
		failed,
		cancelled,
		time.Since(batch.StartTime).Round(time.Second),
	)

	p.updateBotMessage(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, finalText)
}

// executeGroupedBatchTasksWithTarget 执行分组批量转发任务（带自定义目标）
// groupSize: 每组显示的任务数量
func (p *MessageProcessor) executeGroupedBatchTasksWithTarget(ctx context.Context, bot *tgbotapi.BotAPI, taskManager *TaskManager, batch *BatchTask, customTarget int64, groupSize int) {
	defer taskManager.RemoveBatch(batch.UserID, batch.BatchID)

	// 创建取消按钮
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🛑 终止所有任务", fmt.Sprintf("cancel_batch_%d_%d", batch.UserID, batch.BatchID)),
		),
	)

	totalTasks := len(batch.Tasks)
	totalGroups := (totalTasks + groupSize - 1) / groupSize

	// 逐组执行任务
	for groupIndex := 0; groupIndex < totalGroups; groupIndex++ {
		// 计算当前组的任务范围
		startIdx := groupIndex * groupSize
		endIdx := startIdx + groupSize
		if endIdx > totalTasks {
			endIdx = totalTasks
		}

		currentGroupTasks := batch.Tasks[startIdx:endIdx]

		// 更新显示当前组
		statusText := p.buildGroupedBatchStatusText(batch.BatchID, batch.Tasks, startIdx, endIdx)
		p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)

		// 执行当前组的任务
		for _, task := range currentGroupTasks {
			// 检查是否已取消
			task.CancelMutex.Lock()
			if task.Cancelled {
				task.CancelMutex.Unlock()
				// 标记所有剩余任务为已取消
				for j := startIdx; j < totalTasks; j++ {
					if batch.Tasks[j].Status == "pending" {
						batch.Tasks[j].Status = "cancelled"
						batch.Tasks[j].Error = "批次已终止"
					}
				}
				goto done
			}
			task.CancelMutex.Unlock()

			// 检查context是否被取消
			select {
			case <-ctx.Done():
				task.Status = "cancelled"
				task.Error = "批次已终止"
				// 标记所有剩余任务为已取消
				for j := startIdx; j < totalTasks; j++ {
					if batch.Tasks[j].Status == "pending" {
						batch.Tasks[j].Status = "cancelled"
						batch.Tasks[j].Error = "批次已终止"
					}
				}
				goto done
			default:
			}

			// 设置任务状态为运行中
			task.Status = "running"
			task.Progress = 0

			// 更新显示（任务开始）
			statusText := p.buildGroupedBatchStatusText(batch.BatchID, batch.Tasks, startIdx, endIdx)
			p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)

			// 进度回调（单链接转发保持0%直到完成）
			onProgress := func(percent int, line string) {
				task.Progress = percent
				if task.Type == "twitter_download" {
					if strings.Contains(line, "上传") {
						task.Stage = "上传中"
					} else {
						task.Stage = "下载中"
					}
				}
			}

			// 根据任务类型执行 Telegram 转发或 Twitter 下载上传。
			var err error
			if task.Type == "twitter_download" {
				err = p.processTwitterLink(ctx, task.Link, task.Caption, onProgress)
			} else {
				err = p.forwardFromLink(ctx, task.Link, &customTarget, onProgress, !task.Album, p.botSourceEdit(task.Link))
			}

			// 检查context是否被取消
			if ctx.Err() == context.Canceled {
				task.Status = "cancelled"
				task.Error = "用户终止"
			} else if err != nil {
				task.Status = "failed"
				task.Error = err.Error()
				fmt.Printf("❌ %s失败 (taskID=%d, link=%s): %v\n", taskTypeLabel(task.Type), task.ID, task.Link, err)
			} else {
				task.Status = "completed"
				task.Progress = 100
				p.forwardCount++
				fmt.Printf("✅ %s成功 (taskID=%d, link=%s)\n", taskTypeLabel(task.Type), task.ID, task.Link)
			}

			// 更新显示（任务完成）
			statusText = p.buildGroupedBatchStatusText(batch.BatchID, batch.Tasks, startIdx, endIdx)
			p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)

			// 检查任务是否被取消
			if task.Status == "cancelled" {
				// 标记所有剩余任务为已取消
				for j := startIdx; j < totalTasks; j++ {
					if batch.Tasks[j].Status == "pending" {
						batch.Tasks[j].Status = "cancelled"
						batch.Tasks[j].Error = "批次已终止"
					}
				}
				goto done
			}

			// 任务间隔（避免频繁操作）
			time.Sleep(500 * time.Millisecond)
		}

		// 当前组完成，如果不是最后一组，稍作等待再进入下一组
		if groupIndex < totalGroups-1 {
			time.Sleep(1 * time.Second)
		}
	}

done:
	// 最终状态统计
	var completed, failed, cancelled int
	for _, task := range batch.Tasks {
		switch task.Status {
		case "completed":
			completed++
		case "failed":
			failed++
		case "cancelled":
			cancelled++
		}
	}

	finalText := fmt.Sprintf("📦 批次 #%d 已完成\n\n"+
		"总计: %d个任务\n"+
		"✅ 成功: %d\n"+
		"⚠️ 失败: %d\n"+
		"❌ 取消: %d\n\n"+
		"耗时: %v",
		batch.BatchID,
		totalTasks,
		completed,
		failed,
		cancelled,
		time.Since(batch.StartTime).Round(time.Second),
	)

	p.updateBotMessage(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, finalText)
}

// executeBatchTasks 执行批量转发任务
func (p *MessageProcessor) executeBatchTasks(ctx context.Context, bot *tgbotapi.BotAPI, taskManager *TaskManager, batch *BatchTask) {
	defer taskManager.RemoveBatch(batch.UserID, batch.BatchID)

	// 创建取消按钮
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🛑 终止所有任务", fmt.Sprintf("cancel_batch_%d_%d", batch.UserID, batch.BatchID)),
		),
	)

	// 逐个执行任务
	for i, task := range batch.Tasks {
		// 检查是否已取消
		task.CancelMutex.Lock()
		if task.Cancelled {
			task.CancelMutex.Unlock()
			break
		}
		task.CancelMutex.Unlock()

		// 更新任务状态为运行中
		task.Status = "running"
		task.Progress = 0
		if task.Type == "twitter_download" {
			task.Stage = "下载中"
		}
		statusText := p.buildBatchStatusText(batch.BatchID, batch.Tasks)
		p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)

		// 判断是否是文件任务（需要更长的更新间隔）
		isFileTask := strings.HasSuffix(task.Link, ".json")
		updateInterval := 1 * time.Second
		if isFileTask {
			// 文件任务使用更长的更新间隔，避免 Telegram API 限制
			updateInterval = 30 * time.Second
		}

		// 进度更新回调
		lastUpdate := time.Now()
		lastPercent := -1
		onProgress := func(percent int, line string) {
			// fmt.Printf("[DEBUG] 进度回调 (percent=%d, line=%s)\n", percent, line)
			task.Progress = percent
			if task.Type == "twitter_download" && task.Stage != "上传中" {
				if strings.Contains(line, "上传") {
					task.Stage = "上传中"
				} else {
					task.Stage = "下载中"
				}
			}

			// 只在进度变化时保存新行（避免重复）
			if percent != lastPercent {
				task.ProgressMutex.Lock()
				task.ProgressLines = append(task.ProgressLines, fmt.Sprintf("%d%% - %s", percent, line))
				if len(task.ProgressLines) > 5 {
					task.ProgressLines = task.ProgressLines[len(task.ProgressLines)-5:]
				}
				task.ProgressMutex.Unlock()
				lastPercent = percent
			}

			// 限制更新频率；关键阶段必须立即刷新，避免 tdl 上传期间长期显示 0%
			keyStage := percent <= 10 || percent == 15 || percent >= 50
			if keyStage || time.Since(lastUpdate) > updateInterval {
				lastUpdate = time.Now()
				// fmt.Printf("[DEBUG] 更新Bot消息 (taskID=%d, percent=%d)\n", task.ID, percent)
				statusText := p.buildBatchStatusText(batch.BatchID, batch.Tasks)
				p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)
			}
		}

		// 根据任务类型执行 Telegram 转发或 Twitter 下载上传。
		var err error
		if task.Type == "twitter_download" {
			err = p.processTwitterLink(ctx, task.Link, task.Caption, onProgress)
		} else {
			err = p.forwardFromLink(ctx, task.Link, nil, onProgress, !task.Album, p.botSourceEdit(task.Link))
		}

		// 检查context是否被取消
		if ctx.Err() == context.Canceled {
			task.Status = "cancelled"
			task.Error = "用户终止"
		} else if err != nil {
			task.Status = "failed"
			task.Error = err.Error()
			fmt.Printf("❌ %s失败 (taskID=%d, link=%s): %v\n", taskTypeLabel(task.Type), task.ID, task.Link, err)
		} else {
			task.Status = "completed"
			p.forwardCount++
			fmt.Printf("✅ %s成功 (taskID=%d, link=%s)\n", taskTypeLabel(task.Type), task.ID, task.Link)
		}

		// 更新状态显示
		statusText = p.buildBatchStatusText(batch.BatchID, batch.Tasks)

		// 如果是最后一个任务或有任务失败/取消，移除按钮
		if i == len(batch.Tasks)-1 || task.Status == "cancelled" {
			p.updateBotMessage(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText)
		} else {
			p.updateBotMessageWithKeyboard(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, statusText, keyboard)
		}

		// 如果任务被取消，停止执行剩余任务
		if task.Status == "cancelled" {
			// 标记剩余任务为已取消
			for j := i + 1; j < len(batch.Tasks); j++ {
				batch.Tasks[j].Status = "cancelled"
				batch.Tasks[j].Error = "批次已终止"
			}
			break
		}

		// 任务间隔（避免频繁操作）
		if i < len(batch.Tasks)-1 {
			time.Sleep(1 * time.Second)
		}
	}

	// 最终状态统计
	var completed, failed, cancelled int
	for _, task := range batch.Tasks {
		switch task.Status {
		case "completed":
			completed++
		case "failed":
			failed++
		case "cancelled":
			cancelled++
		}
	}

	finalText := fmt.Sprintf("📦 批次 #%d 已完成\n\n"+
		"总计: %d个任务\n"+
		"✅ 成功: %d\n"+
		"⚠️ 失败: %d\n"+
		"❌ 取消: %d\n\n"+
		"耗时: %v",
		batch.BatchID,
		len(batch.Tasks),
		completed,
		failed,
		cancelled,
		time.Since(batch.StartTime).Round(time.Second),
	)

	p.updateBotMessage(bot, batch.StatusMsg.Chat.ID, batch.StatusMsg.MessageID, finalText)
}

// handleCallbackQuery 处理回调查询（按钮点击）
func (p *MessageProcessor) handleCallbackQuery(ctx context.Context, bot *tgbotapi.BotAPI, taskManager *TaskManager, query *tgbotapi.CallbackQuery) {
	// 解析回调数据: cancel_batch_<userID>_<batchID>
	parts := strings.Split(query.Data, "_")
	if len(parts) != 4 || parts[0] != "cancel" || parts[1] != "batch" {
		callback := tgbotapi.NewCallback(query.ID, "⚠️ 无效的操作")
		bot.Request(callback)
		return
	}

	var userID, batchID int64
	fmt.Sscanf(parts[2], "%d", &userID)
	fmt.Sscanf(parts[3], "%d", &batchID)

	// 权限验证
	if query.From.ID != userID {
		callback := tgbotapi.NewCallback(query.ID, "❌ 无权操作他人的任务")
		bot.Request(callback)
		return
	}

	// 取消批量任务
	if taskManager.CancelBatch(userID, int(batchID)) {
		fmt.Printf("✅ 用户终止批量任务 (userID=%d, batchID=%d)\n", userID, batchID)
		callback := tgbotapi.NewCallback(query.ID, "✅ 所有任务已终止")
		bot.Request(callback)
	} else {
		callback := tgbotapi.NewCallback(query.ID, "⚠️ 任务不存在或已完成")
		bot.Request(callback)
	}
}

// handleDocumentMessage 处理文档文件消息
func (p *MessageProcessor) handleDocumentMessage(ctx context.Context, bot *tgbotapi.BotAPI, taskManager *TaskManager, msg *tgbotapi.Message) {
	doc := msg.Document

	// 检查文件类型
	if !strings.HasSuffix(doc.FileName, ".json") {
		p.sendBotReply(bot, msg.Chat.ID, msg.MessageID,
			"❌ 仅支持 .json 文件\n\n"+
				"请发送格式：目标ID.json\n"+
				"例如：123456789.json")
		return
	}

	// 从文件名提取转发目标 ID
	fileNameWithoutExt := strings.TrimSuffix(doc.FileName, ".json")
	var forwardTarget int64
	if _, err := fmt.Sscanf(fileNameWithoutExt, "%d", &forwardTarget); err != nil {
		p.sendBotReply(bot, msg.Chat.ID, msg.MessageID,
			"❌ 文件名格式错误\n\n"+
				"文件名必须是目标ID\n"+
				"例如：123456789.json\n\n"+
				"当前文件名："+doc.FileName)
		return
	}

	// 检查文件大小（限制 100MB）
	if doc.FileSize > 100*1024*1024 {
		p.sendBotReply(bot, msg.Chat.ID, msg.MessageID,
			"❌ 文件过大\n\n"+
				fmt.Sprintf("文件大小: %.2f MB\n", float64(doc.FileSize)/(1024*1024))+
				"最大限制: 100 MB")
		return
	}

	fmt.Printf("📄 收到文档文件 (fileName=%s, fileSize=%d, userID=%d, forwardTarget=%d)\n", doc.FileName, doc.FileSize, msg.From.ID, forwardTarget)

	// 发送下载中提示
	statusMsg := p.sendBotMessage(bot, msg.Chat.ID,
		fmt.Sprintf("📥 正在下载文件: %s\n文件大小: %.2f MB\n转发目标: %d\n\n请稍候...",
			doc.FileName,
			float64(doc.FileSize)/(1024*1024),
			forwardTarget))
	if statusMsg == nil {
		fmt.Printf("❌ 无法发送文件处理状态消息 (fileName=%s)\n", doc.FileName)
		return
	}

	// 获取文件下载链接
	fileConfig := tgbotapi.FileConfig{FileID: doc.FileID}
	file, err := bot.GetFile(fileConfig)
	if err != nil {
		fmt.Printf("❌ 获取文件失败: %v\n", err)
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID,
			"❌ 获取文件失败: "+err.Error())
		return
	}

	// 仅使用随机临时文件，避免用户文件名造成路径穿越或覆盖现有文件。
	fileURL := file.Link(bot.Token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, "❌ 创建下载请求失败: "+err.Error())
		return
	}
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("❌ 下载文件失败: %v\n", err)
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, "❌ 下载文件失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("Telegram 文件下载返回 HTTP %d", resp.StatusCode)
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, "❌ 下载文件失败: "+err.Error())
		return
	}
	const maxJSONFileSize int64 = 100 * 1024 * 1024
	if resp.ContentLength > maxJSONFileSize {
		err := fmt.Errorf("文件超过 100 MB 限制")
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, "❌ 下载文件失败: "+err.Error())
		return
	}
	tmpFile, err := os.CreateTemp("", "tdl-msgproce-json-*.json")
	if err != nil {
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, "❌ 创建临时文件失败: "+err.Error())
		return
	}
	tmpFilePath := tmpFile.Name()
	written, err := io.Copy(tmpFile, io.LimitReader(resp.Body, maxJSONFileSize+1))
	closeErr := tmpFile.Close()
	if err != nil || closeErr != nil {
		if err == nil {
			err = closeErr
		}
		fmt.Printf("❌ 保存文件失败: %v\n", err)
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, "❌ 保存文件失败: "+err.Error())
		return
	}
	if written > maxJSONFileSize {
		err := fmt.Errorf("实际文件超过 100 MB 限制")
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID, "❌ 下载文件失败: "+err.Error())
		return
	}

	fmt.Printf("✅ 文件下载成功 (filePath=%s, size=%d)\n", tmpFilePath, written)

	// 更新状态 - 文件下载完成
	p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID,
		fmt.Sprintf("✅ 文件下载成功\n\n文件: %s\n大小: %.2f MB\n转发目标: %d\n\n🚀 准备开始转发...",
			doc.FileName,
			float64(written)/(1024*1024),
			forwardTarget))

	time.Sleep(2 * time.Second)

	// 直接使用原始文件
	finalFilePath := tmpFilePath

	// 解析 JSON 文件获取消息链接
	links, err := p.parseJSONMessages(finalFilePath)
	if err != nil {
		fmt.Printf("❌ 解析 JSON 文件失败: %v\n", err)
		p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID,
			fmt.Sprintf("❌ 解析文件失败\n\n错误: %s", err.Error()))
		os.Remove(tmpFilePath)
		return
	}

	fmt.Printf("✅ JSON 解析完成 (file=%s, totalMessages=%d)\n", finalFilePath, len(links))

	// 创建转发任务（每5条消息为一组）
	batchID := taskManager.GetNextBatchID(msg.From.ID)
	var allTasks []*ForwardTask

	for _, link := range links {
		taskID := taskManager.GetNextTaskID(msg.From.ID)
		task := &ForwardTask{
			ID:        taskID,
			Link:      link,
			Type:      "telegram_forward",
			UserID:    msg.From.ID,
			Status:    "pending",
			Cancelled: false,
		}
		allTasks = append(allTasks, task)
	}

	// 更新状态消息为任务概览
	p.updateBotMessage(bot, statusMsg.Chat.ID, statusMsg.MessageID,
		fmt.Sprintf("⚠️ 批量转发任务\n\n"+
			"📊 任务概览：\n"+
			"• 总消息数: %d\n"+
			"• 转发目标: %d\n"+
			"• 分组数: %d (每组5条)\n\n"+
			"📌 注意事项：\n"+
			"• 大规模迁移可能需要数小时甚至数天\n"+
			"• 程序无超时限制，会持续运行直到完成\n"+
			"• 可随时点击按钮终止任务\n"+
			"• 建议保持程序稳定运行\n"+
			"• Bot 会实时更新当前组的进度\n"+
			"• 任务完成后将自动删除文件\n\n"+
			"即将开始执行...",
			len(links), forwardTarget, (len(links)+4)/5))
	time.Sleep(3 * time.Second)

	// 创建取消按钮
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🛑 终止所有任务", fmt.Sprintf("cancel_batch_%d_%d", msg.From.ID, batchID)),
		),
	)

	// 初始显示第一组任务（最多5个）
	firstGroupSize := 5
	if len(allTasks) < firstGroupSize {
		firstGroupSize = len(allTasks)
	}
	firstGroupTasks := allTasks[:firstGroupSize]

	// 发送汇总状态消息
	statusText := p.buildBatchStatusText(batchID, firstGroupTasks)
	batchStatusMsg := p.sendBotMessageWithKeyboard(bot, msg.Chat.ID, statusText, keyboard)
	if batchStatusMsg == nil {
		os.Remove(tmpFilePath) // 清理文件
		return
	}

	// 创建可取消的 context
	batchCtx, cancel := context.WithCancel(ctx)

	// 创建批量任务（包含所有任务用于统计）
	batch := &BatchTask{
		BatchID:   batchID,
		UserID:    msg.From.ID,
		Tasks:     allTasks,
		StatusMsg: batchStatusMsg,
		Cancel:    cancel,
		StartTime: time.Now(),
	}

	// 添加到任务管理器
	taskManager.AddBatch(batch)

	// 异步执行分组批量转发
	go func() {
		p.executeGroupedBatchTasksWithTarget(batchCtx, bot, taskManager, batch, forwardTarget, 5)
		// 任务完成后清理文件
		time.Sleep(2 * time.Second) // 等待最后的状态更新

		// 删除文件
		if err := os.Remove(finalFilePath); err != nil {
			fmt.Printf("⚠️  删除文件失败 (filePath=%s): %v\n", finalFilePath, err)
		} else {
			fmt.Printf("✅ 文件已删除 (filePath=%s)\n", finalFilePath)
		}
	}()
}
