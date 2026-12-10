package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"star-fire/internal/models"
	"star-fire/pkg/public"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sashabaranov/go-openai"
)

// HandleEmbeddingRequest 处理embedding请求
func HandleEmbeddingRequest(c *gin.Context, server *models.Server) {
	var request openai.EmbeddingRequest

	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	userID := c.GetString("user_id")
	model := string(request.Model)
	client := server.LoadBalanceEmbedding(model, userID, nil)
	if client == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No available client for embedding model"})
		return
	}

	// Balance pre-check: reject if balance insufficient (OpenAI-compatible error)
	balance, _, _ := server.UserDB.GetBalance(userID)
	if balance <= 0 {
		c.JSON(http.StatusPaymentRequired, gin.H{
			"error": gin.H{
				"message": "You exceeded your current quota, please check your plan and billing details. For more information on this error, see https://platform.openai.com/docs/guides/error-codes/api-errors.",
				"type":    "insufficient_quota",
				"param":   nil,
				"code":    "insufficient_quota",
			},
		})
		return
	}

	ctx := c.Request.Context()
	exclude := map[string]bool{}
	for client != nil && ctx.Err() == nil {
		if reserved := server.ReserveEmbeddingClient(client, model); reserved != nil {
			node := &nodeAttempt{server: server, client: client, model: reserved}
			defer node.close()
			handleEmbeddingResponse(c, node, request)
			return
		}
		exclude[client.ID] = true
		client = server.LoadBalanceEmbedding(model, userID, exclude)
	}
	if ctx.Err() == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No available client for embedding model"})
	}
}

func handleEmbeddingResponse(c *gin.Context, node *nodeAttempt, request openai.EmbeddingRequest) {
	ctx := c.Request.Context()
	conn, err := node.open(ctx, public.WSMessage{Type: public.EMBEDDING_REQUEST, Content: request}, time.Time{})
	var response nodeResponseFrame
	if err == nil {
		response, err = conn.readFrame()
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Printf("embedding response from client %s: %v", node.client.ID, err)
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			c.JSON(http.StatusGatewayTimeout, gin.H{"error": "Embedding node timed out"})
		} else {
			c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to receive embedding response"})
		}
		return
	}

	switch response.Type {
	case public.EMBEDDING_RESPONSE:
		node.finished = true
		handleStandardEmbeddingResponse(c, node, response)
	case public.MODEL_ERROR:
		node.finished = true
		log.Printf("Embedding model error: %s", response.errorMessage())
		c.JSON(http.StatusInternalServerError, gin.H{"error": response.Content})
	default:
		node.finished = response.Type == public.CLOSE
		log.Printf("Unexpected embedding response from client %s: %s", node.client.ID, response.Type)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Invalid embedding response from node"})
	}
}

// handleStandardEmbeddingResponse 处理标准embedding响应
func handleStandardEmbeddingResponse(c *gin.Context, node *nodeAttempt, response nodeResponseFrame) {
	server, fingerPrint, clientID, ippm := node.server, node.fingerprint, node.client.ID, node.model.IPPM
	// 将响应内容转换为OpenAI embedding响应格式
	var embeddingResp openai.EmbeddingResponse
	if err := json.Unmarshal(response.Content, &embeddingResp); err != nil {
		log.Printf("Error unmarshaling embedding response: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Error processing response"})
		return
	}

	// 计算token使用量和收益
	inputTokens := calculateEmbeddingTokens(embeddingResp)
	revenue := float64(inputTokens) * ippm / 1000000 // embedding只有输入tokens

	// 获取用户信息和API Key信息（从中间件中获取）
	userID := c.GetString("user_id")

	// 生成请求ID
	requestID := fmt.Sprintf("emb_%s_%d", fingerPrint, time.Now().Unix())

	// 记录token使用情况
	cost := float64(inputTokens) * ippm / 1000000 // embedding只有输入tokens
	if cost < 0 {
		cost = 0
	}

	// Deduct balance
	if err := server.UserDB.DeductBalance(userID, cost); err != nil {
		log.Printf("余额扣费失败(embedding): user=%s, cost=%.6f, error=%v", userID, cost, err)
		// Continue recording usage even if deduction fails
	}

	tokenUsage := models.TokenUsage{
		RequestID:    requestID,
		UserID:       userID,
		APIKey:       c.GetString("api_key"),
		ClientID:     clientID,
		ClientIP:     c.ClientIP(),
		Model:        string(embeddingResp.Model),
		IPPM:         ippm,
		OPPM:         0.0, // embedding没有输出tokens
		InputTokens:  inputTokens,
		OutputTokens: 0, // embedding没有输出tokens
		TotalTokens:  inputTokens,
		RequestType:  "embedding",
		Revenue:      revenue,
		Cost:         cost,
		Fingerprint:  fingerPrint,
		Timestamp:    time.Now(),
		CreatedAt:    time.Now(),
	}

	if err := server.TokenUsageDB.RecordTokenUsage(tokenUsage); err != nil {
		log.Printf("Error recording embedding token usage: %v", err)
		// 即使记录失败，也继续返回响应
	} else {
		log.Printf("Embedding usage recorded - User: %s, Model: %s, Tokens: %d, Revenue: %.6f",
			userID, embeddingResp.Model, inputTokens, revenue)
	}

	log.Printf("Embedding completed - Fingerprint: %s, Input Tokens: %d, Revenue: %.6f",
		fingerPrint, inputTokens, revenue)

	// 返回embedding响应
	c.JSON(http.StatusOK, embeddingResp)
}

// calculateEmbeddingTokens 计算embedding请求的token数量
func calculateEmbeddingTokens(response openai.EmbeddingResponse) int {
	if response.Usage.TotalTokens > 0 {
		return response.Usage.TotalTokens
	}

	// 如果没有usage信息，基于输入估算token数量
	// 这是一个简单的估算，实际情况可能需要更精确���计算
	totalTokens := 0
	for _, embedding := range response.Data {
		// 估算：每个embedding大约对应输入文本的token数量
		// 这里使用embedding维度作为粗略估算（实际应该基于输入文本）
		if len(embedding.Embedding) > 0 {
			totalTokens += len(embedding.Embedding) / 10 // 粗略估算
		}
	}

	if totalTokens == 0 {
		totalTokens = 100 // 最小默认值
	}

	return totalTokens
}
