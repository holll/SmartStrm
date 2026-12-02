// Package webhook 实现任务触发与 Emby 删除同步
package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"smartstrm/internal/config"
	"smartstrm/internal/db"
	"smartstrm/internal/task"
)

// Handler Webhook 处理器
type Handler struct {
	cfg *config.Config
	mgr *task.Manager
	db  *db.DB
}

// New 创建 Webhook 处理器
func New(cfg *config.Config, mgr *task.Manager, database *db.DB) *Handler {
	return &Handler{cfg: cfg, mgr: mgr, db: database}
}

// audit 写入审计
func (h *Handler) audit(user, action, target, detail string) {
	if h.db != nil {
		_ = h.db.InsertAudit(user, action, target, detail)
	}
}

// logWebhook 写入 webhook 处理日志（收到的通知 / 执行动作 / 结果）
func (h *Handler) logWebhook(l db.WebhookLog) {
	if h.db != nil {
		_ = h.db.InsertWebhookLog(l)
	}
}

// Register 注册路由
// 任务触发与 Emby 删除同步共用 /webhook/{token}，按请求体内容自动分派；
// /webhook/emby/{token} 保留兼容旧地址（已在 Emby 中配置的无需改动）
func (h *Handler) Register(r *gin.Engine) {
	r.POST("/webhook/:token", h.dispatch)
	r.POST("/webhook/emby/:token", h.dispatch)
}

// dispatch 统一入口：按请求体区分 Emby 通知与任务触发
func (h *Handler) dispatch(c *gin.Context) {
	cfg := h.cfg.Snapshot()
	if c.Param("token") != cfg.Webhook.Token {
		c.JSON(http.StatusForbidden, gin.H{"error": "无效的 token"})
		return
	}
	// 限制请求体大小（1MB），防超大 body 耗尽内存
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	body, _ := io.ReadAll(c.Request.Body)
	var wh embyWebhook
	if err := json.Unmarshal(body, &wh); err == nil && wh.Event != "" {
		h.embyDelete(c, cfg, body, wh)
		return
	}
	h.trigger(c, body)
}

// triggerReq 任务触发请求
type triggerReq struct {
	StrTask string `json:"strmtask"`
	Task    string `json:"task"`
}

// trigger 外部工具（QAS/CloudSaver/脚本）转存后触发任务
func (h *Handler) trigger(c *gin.Context, body []byte) {
	var req triggerReq
	if err := json.Unmarshal(body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "JSON 解析失败"})
		return
	}
	tasks := req.StrTask
	if tasks == "" {
		tasks = req.Task
	}
	if tasks == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 strmtask 字段"})
		return
	}
	var names []string
	var failed []string
	for name := range strings.SplitSeq(tasks, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		names = append(names, name)
		if err := h.mgr.Run(name); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
		}
	}
	result := "ok"
	if len(failed) > 0 {
		if len(failed) < len(names) {
			result = "partial"
		} else {
			result = "failed"
		}
	}
	h.audit("webhook", "task_trigger", tasks, strings.Join(failed, ";"))
	h.logWebhook(db.WebhookLog{
		Kind: "task", Event: "task_trigger", Payload: string(body),
		Action: "task_trigger", Target: tasks,
		Result: result, Detail: strings.Join(failed, ";"),
	})
	if len(failed) > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": strings.Join(failed, "; ")})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ============ Emby 删除同步 ============

// embyWebhook Emby 通知结构
type embyWebhook struct {
	Event string `json:"Event"`
	Item  struct {
		Path string `json:"Path"`
	} `json:"Item"`
}

// embyDelete Emby 删除通知 → 删除远端存储文件
func (h *Handler) embyDelete(c *gin.Context, cfg *config.Config, body []byte, wh embyWebhook) {
	es := cfg.Webhook.EmbyDeleteSync
	// 记录完整处理日志：收到的通知、动作、远端路径、结果
	logWebhook := func(action, target, remote, result, detail string) {
		h.logWebhook(db.WebhookLog{
			Kind: "emby", Event: wh.Event, Payload: string(body),
			Action: action, Target: target, RemotePath: remote,
			Result: result, Detail: detail,
		})
	}

	if !es.Enabled {
		logWebhook("emby_delete", wh.Item.Path, "", "skipped", "Emby 删除同步未启用")
		c.String(http.StatusOK, "ignored: emby 删除同步未启用")
		return
	}

	log.Printf("Emby webhook: %s", string(body))
	switch wh.Event {
	case "item.deleted", "ItemDeleted":
	default:
		logWebhook("emby_delete", wh.Item.Path, "", "skipped", "不支持的事件类型: "+wh.Event)
		c.String(http.StatusOK, "ignored")
		return
	}
	if wh.Item.Path == "" {
		logWebhook("emby_delete", "", "", "skipped", "物品通知缺少 Item.Path")
		c.String(http.StatusOK, "ok")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	remotePath, err := removeRemote(ctx, cfg, wh.Item.Path)
	if err != nil {
		h.audit("webhook", "emby_delete_failed", wh.Item.Path, err.Error())
		logWebhook("emby_delete_failed", wh.Item.Path, remotePath, "failed", err.Error())
		log.Printf("Emby 删除同步失败: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	h.audit("webhook", "emby_delete", wh.Item.Path, "")
	logWebhook("emby_delete", wh.Item.Path, remotePath, "ok", "已删除远端文件")
	log.Printf("Emby 删除同步: %s -> %s", wh.Item.Path, remotePath)
	c.String(http.StatusOK, "ok")
}
