package user_handlers

import (
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"star-fire/internal/models"
	"star-fire/pkg/utils"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

const (
	registerCode = "register"
	resetCode    = "reset-password"
	codeLifetime = 10 * time.Minute
)

type codeKey struct {
	email, purpose string
}

type codeInfo struct {
	code      string
	expiresAt time.Time
	attempts  int
	userID    string
	email     string
	version   uint64
}

type UserHandler struct {
	server    *models.Server
	sendMail  func(to, subject, body string) error
	codeMutex sync.Mutex
	codes     map[codeKey]*codeInfo
}

func NewUserHandler(server *models.Server) *UserHandler {
	return &UserHandler{
		server: server,
		codes:  make(map[codeKey]*codeInfo),
		sendMail: func(to, subject, body string) error {
			m := server.MailService
			if m == nil {
				return fmt.Errorf("mail service unavailable")
			}
			return utils.SendEmail(to, subject, body, m.FromAddress, m.SMTPServer, m.SMTPUsername, m.SMTPPassword, m.SMTPPort)
		},
	}
}

func (uh *UserHandler) consumeCode(key codeKey, code string) *codeInfo {
	uh.codeMutex.Lock()
	defer uh.codeMutex.Unlock()
	entry := uh.codes[key]
	if entry == nil || entry.code == "" || entry.attempts >= 5 || !time.Now().Before(entry.expiresAt) {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(entry.code), []byte(code)) != 1 {
		entry.attempts++
		return nil
	}
	delete(uh.codes, key)
	return entry
}

func (uh *UserHandler) SendVerificationCode(c *gin.Context) {
	var req struct {
		Email   string `json:"email" binding:"required,email"`
		Purpose string `json:"purpose" binding:"omitempty,oneof=register reset-password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "邮箱地址或验证码用途无效"})
		return
	}
	if req.Purpose == "" {
		req.Purpose = registerCode
	}
	key := codeKey{req.Email, req.Purpose}
	label := "注册"
	success := gin.H{"message": "验证码已发送"}
	entry := &codeInfo{email: req.Email}
	if req.Purpose == resetCode {
		label = "重置密码"
		success = gin.H{"message": "如该邮箱已注册，重置密码验证码将发送至您的邮箱"}
		user, err := uh.server.UserDB.PasswordResetUser(req.Email)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "发送验证码失败"})
			return
		}
		if user == nil {
			c.JSON(http.StatusOK, success)
			return
		}
		key.email = strings.ToLower(user.Email)
		entry.userID, entry.email, entry.version = user.ID, user.Email, user.SessionVersion
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成验证码失败"})
		return
	}
	code := fmt.Sprintf("%06d", n.Int64())
	now := time.Now()
	entry.expiresAt = now.Add(codeLifetime)
	uh.codeMutex.Lock()
	for k, previous := range uh.codes {
		if !now.Before(previous.expiresAt) {
			delete(uh.codes, k)
		}
	}
	previous := uh.codes[key]
	if req.Purpose == resetCode && previous != nil && previous.userID == entry.userID &&
		previous.version == entry.version && previous.expiresAt.Sub(now) > codeLifetime-time.Minute {
		uh.codeMutex.Unlock()
		c.JSON(http.StatusOK, success)
		return
	}
	// Reserve the slot during SMTP delivery, but only activate the latest successful send.
	uh.codes[key] = entry
	uh.codeMutex.Unlock()

	subject := "星火算力计划 - " + label + "验证码"
	body := fmt.Sprintf("<p>您好，</p><p>您的%s验证码是：<strong>%s</strong></p><p>验证码有效期为10分钟，请勿向他人透露。</p>", label, code)
	err = uh.sendMail(entry.email, subject, body)
	uh.codeMutex.Lock()
	if uh.codes[key] == entry {
		if err == nil {
			entry.code = code
		} else {
			delete(uh.codes, key)
		}
	}
	uh.codeMutex.Unlock()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "发送验证码失败"})
		return
	}
	c.JSON(http.StatusOK, success)
}

// Register 用户注册
func (uh *UserHandler) Register(c *gin.Context, server *models.Server) {
	var req struct {
		Email    string `json:"email" binding:"required,email"`
		Username string `json:"username" binding:"required"`
		Password string `json:"password" binding:"required,min=6"`
		Code     string `json:"code" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供完整的注册信息"})
		return
	}

	if uh.consumeCode(codeKey{req.Email, registerCode}, req.Code) == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "验证码无效或已过期"})
		return
	}

	// 检查邮箱是否已注册
	if server.UserDB.UserExistsByEmail(req.Email) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "邮箱已被注册"})
		return
	}

	// 检查用户名是否已存在
	if server.UserDB.UserExistsByUsername(req.Username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "用户名已被使用"})
		return
	}

	// 加密密码
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "密码加密失败"})
		return
	}

	// 创建用户
	user := models.User{
		Email:    req.Email,
		Username: req.Username,
		Password: string(hashedPassword),
	}

	// search the max user ID and set new user ID
	// 并发注册时两个请求可能取到相同 maxID，SaveUser 会因主键冲突失败，
	// 故重试最多 3 次，每次重新读取最新 maxID。
	var registerErr error
	for attempt := 0; attempt < 3; attempt++ {
		maxID, err := server.UserDB.GetMaxUserID()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "获取用户ID失败"})
			return
		}
		user.ID = fmt.Sprintf("%d", maxID+1) // 假设ID是数字类型，转换为字符串
		registerErr = server.UserDB.SaveUser(&user)
		if registerErr == nil {
			break
		}
	}
	if registerErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "用户注册失败"})
		return
	}

	// 新注册会员赠送余额（从数据库动态读取，无需重启）
	bonus := server.SystemConfigDB.GetFloat(models.ConfigKeyRegisterBonus, 0)
	if bonus > 0 {
		if err := server.UserDB.AddBalance(user.ID, bonus); err != nil {
			log.Printf("赠送注册余额失败 user=%s: %v", user.ID, err)
		}
	}

	// 通知管理员有新会员注册
	if server.NotificationDB != nil {
		adminUsers, _, _ := server.UserDB.ListUsers(1, 100)
		for _, admin := range adminUsers {
			if admin.Role == "admin" {
				_ = server.NotificationDB.Create(
					admin.ID,
					"register",
					"新用户注册",
					fmt.Sprintf("新用户 %s（%s）已注册", user.Username, user.Email),
				)
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"message": "注册成功"})
}
