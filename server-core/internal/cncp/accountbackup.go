package cncp

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ——————————————————————————— 云端配置备份 ———————————————————————————
// 客户端「备份与恢复」的服务端存储：每个账号一份最新配置（覆盖式）。
//
// 备份内容**只有应用偏好**（界面设置），没有节点与订阅 —— 节点跟着账号
// 的套餐走，换设备时重新取配置就能拿到；把节点也存进来，只会让
// 「我在 A 设备删掉的节点在 B 设备复活」。所以这里按账号隔离、存明文
// JSON 就够：真正的敏感数据（订阅地址、上游明文）从来不会进这份备份。

type accountBackupBody struct {
	Config string `json:"config"`
}

// handleBackupGet 取回当前账号的云端配置备份。
//
// 云端还是空的时 data 为 null，客户端据此走「首次自动上传」。
func (h *Handler) handleBackupGet(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		WriteMethodNotAllowed(writer, http.MethodGet)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	config, updatedAt, err := h.service.AccountBackup(session.Account.AccountID)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	if config == "" {
		WriteOK(writer, nil)

		return
	}

	WriteOK(writer, map[string]any{
		"config":    json.RawMessage(config),
		"updatedAt": updatedAt,
	})
}

// handleBackupSave 保存当前账号的云端配置备份（覆盖式）。
func (h *Handler) handleBackupSave(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	body, err := readAccountBackupBody(writer, request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	now := time.Now().Unix()
	if err := h.service.SaveAccountBackup(session.Account.AccountID, body.Config, now); err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{"updatedAt": now})
}

func readAccountBackupBody(writer http.ResponseWriter, request *http.Request) (*accountBackupBody, error) {
	limited := http.MaxBytesReader(writer, request.Body, store.MaxAccountBackupBytes+4096)
	var body accountBackupBody
	if err := json.NewDecoder(limited).Decode(&body); err != nil {
		return nil, FailWith(CodeInvalidRequest, "The backup body is not a valid request body.")
	}

	config := []byte(body.Config)
	if len(config) == 0 || !json.Valid(config) {
		return nil, FailWith(CodeInvalidRequest, "The backup must be a complete config JSON.")
	}

	if len(config) > store.MaxAccountBackupBytes {
		return nil, FailWith(CodeInvalidRequest, "The backup is too large.")
	}

	return &body, nil
}

// AccountBackup 转发到存储层：取该账号的云端配置备份。
func (s *Service) AccountBackup(accountID string) (string, int64, error) {
	return s.store.AccountBackup(accountID)
}

// SaveAccountBackup 转发到存储层：保存该账号的云端配置备份。
func (s *Service) SaveAccountBackup(accountID, config string, now int64) error {
	return s.store.SaveAccountBackup(accountID, config, now)
}
