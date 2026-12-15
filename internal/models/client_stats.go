package models

import (
	"log"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ClientStats 记录 client 的在线稳定性（SLA）与服务等级统计。
// 用于 smart 负载均衡算法的 stability（在线稳定性）与 service（服务等级）维度。
type ClientStats struct {
	ClientID           string    `gorm:"primaryKey"`
	TotalOnlineSeconds int64     // 累计在线秒数
	DisconnectCount    int64     // 累计掉线次数
	LastOnlineAt       time.Time // 最近一次上线时间
	UpdatedAt          time.Time
}

// ClientStatsDB
type ClientStatsDB struct {
	db *gorm.DB
}

// NewClientStatsDB
func NewClientStatsDB(db *gorm.DB) *ClientStatsDB {
	if err := db.AutoMigrate(&ClientStats{}); err != nil {
		log.Fatalf("migrate client stats table: %v", err)
	}
	return &ClientStatsDB{db: db}
}

// GetOrCreate 获取指定 client 的统计记录，不存在则创建默认记录。
func (csdb *ClientStatsDB) GetOrCreate(clientID string) (*ClientStats, error) {
	var stats ClientStats
	err := csdb.db.Where("client_id = ?", clientID).First(&stats).Error
	if err == gorm.ErrRecordNotFound {
		stats = ClientStats{
			ClientID:     clientID,
			LastOnlineAt: time.Now(),
		}
		if err := csdb.db.Create(&stats).Error; err != nil {
			return nil, err
		}
		return &stats, nil
	}
	if err != nil {
		return nil, err
	}
	return &stats, nil
}

// RecordOnline 记录 client 上线：设置 LastOnlineAt = now。
func (csdb *ClientStatsDB) RecordOnline(clientID string) error {
	return csdb.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "client_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_online_at", "updated_at"}),
	}).Create(&ClientStats{ClientID: clientID, LastOnlineAt: time.Now()}).Error
}

// RecordOffline uses the lifetime of the closing socket, even after a same-ID reconnect.
func (csdb *ClientStatsDB) RecordOffline(clientID string, uptime time.Duration) error {
	return csdb.db.Model(&ClientStats{}).Where("client_id = ?", clientID).Updates(map[string]interface{}{
		"total_online_seconds": gorm.Expr("total_online_seconds + ?", int64(uptime/time.Second)),
		"disconnect_count":     gorm.Expr("disconnect_count + 1"),
	}).Error
}

// GetStats 获取指定 client 的统计记录。
func (csdb *ClientStatsDB) GetStats(clientID string) (*ClientStats, error) {
	return csdb.GetOrCreate(clientID)
}

// GetStatsBatch 批量拉取统计（不存在的 ID 不在结果里，调用方按缺失处理）。
func (csdb *ClientStatsDB) GetStatsBatch(clientIDs []string) (map[string]*ClientStats, error) {
	return getStatsBatch(csdb.db, clientIDs)
}

func getStatsBatch(db *gorm.DB, clientIDs []string) (map[string]*ClientStats, error) {
	var rows []*ClientStats
	if err := db.Where("client_id IN ?", clientIDs).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]*ClientStats, len(rows))
	for _, r := range rows {
		out[r.ClientID] = r
	}
	return out, nil
}
