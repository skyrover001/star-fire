package user_handlers

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"star-fire/internal/models"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func validNewPassword(password string) bool {
	return len(password) <= 72 && utf8.RuneCountInString(password) >= 8
}

func (uh *UserHandler) ResetPassword(c *gin.Context) {
	var req struct {
		Email       string `json:"email" binding:"required,email"`
		Code        string `json:"code" binding:"required,len=6,numeric"`
		NewPassword string `json:"newPassword" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !validNewPassword(req.NewPassword) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供注册邮箱、6位验证码和有效的新密码（至少8个字符，最多72字节）"})
		return
	}
	entry := uh.consumeCode(codeKey{strings.ToLower(req.Email), resetCode}, req.Code)
	if entry == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "验证码无效或已过期，请重新获取"})
		return
	}
	uh.replacePassword(c, entry.userID, entry.email, entry.version, req.NewPassword)
}

func (uh *UserHandler) ChangePassword(c *gin.Context) {
	value, _ := c.Get("user")
	user, ok := value.(*models.User)
	if !ok || user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请先登录"})
		return
	}
	var req struct {
		CurrentPassword string `json:"currentPassword" binding:"required"`
		NewPassword     string `json:"newPassword" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !validNewPassword(req.NewPassword) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供当前密码和有效的新密码（至少8个字符，最多72字节）"})
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.CurrentPassword)) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "当前密码不正确"})
		return
	}
	if req.CurrentPassword == req.NewPassword {
		c.JSON(http.StatusBadRequest, gin.H{"error": "新密码不能与当前密码相同"})
		return
	}
	uh.replacePassword(c, user.ID, user.Email, user.SessionVersion, req.NewPassword)
}

func (uh *UserHandler) replacePassword(c *gin.Context, id, email string, version uint64, password string) {
	updated, err := uh.server.UserDB.ReplacePassword(id, email, version, password)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "密码更新失败，请重试"})
		return
	}
	if !updated {
		c.JSON(http.StatusBadRequest, gin.H{"error": "账号信息已变更，请重新验证"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "密码已更新，请重新登录"})
}
