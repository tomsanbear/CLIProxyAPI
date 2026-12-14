package management

import (
	"errors"
	"net/http"
	"os"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	log "github.com/sirupsen/logrus"
)

type kvHandoffRequest struct {
	Name string `json:"name"`
}

// ExportKVHandoff writes a snapshot of the local KV store to a named file in the
// handoff directory ("handoff/" next to the KV file) for another process to import.
func (h *Handler) ExportKVHandoff(c *gin.Context) {
	name, ok := bindKVHandoffName(c)
	if !ok {
		return
	}
	result, errExport := kvstore.ExportLocal(name)
	if errExport != nil {
		writeKVHandoffError(c, "export", errExport)
		return
	}
	c.JSON(http.StatusOK, gin.H{"name": name, "path": result.Path, "size": result.Size})
}

// ImportKVHandoff merges a named KV store file from the handoff directory into
// the local KV store, keeping unexpired entries with their remaining TTL.
func (h *Handler) ImportKVHandoff(c *gin.Context) {
	name, ok := bindKVHandoffName(c)
	if !ok {
		return
	}
	result, errImport := kvstore.ImportLocal(name)
	if errImport != nil {
		writeKVHandoffError(c, "import", errImport)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"name":    name,
		"copied":  result.Copied,
		"merged":  result.Merged,
		"skipped": result.Skipped,
		"expired": result.Expired,
	})
}

func bindKVHandoffName(c *gin.Context) (string, bool) {
	var req kvHandoffRequest
	if errBind := c.ShouldBindJSON(&req); errBind != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(errBind, http.StatusBadRequest), gin.H{"error": "invalid request body"})
		return "", false
	}
	if errName := kvstore.ValidateHandoffName(req.Name); errName != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name must be 1-255 characters from [A-Za-z0-9._-], not start with '.', and not contain '..'"})
		return "", false
	}
	return req.Name, true
}

func writeKVHandoffError(c *gin.Context, op string, err error) {
	status := http.StatusInternalServerError
	msg := "kv handoff " + op + " failed"
	switch {
	case errors.Is(err, kvstore.ErrHandoffInvalidName):
		status, msg = http.StatusBadRequest, "invalid handoff file name"
	case errors.Is(err, kvstore.ErrHandoffRemoteKV):
		status, msg = http.StatusConflict, "kv store is remote (home mode); handoff applies only to the local kv store"
	case errors.Is(err, kvstore.ErrHandoffDisabled):
		status, msg = http.StatusConflict, "local kv store is disabled"
	case errors.Is(err, kvstore.ErrHandoffUnavailable):
		status, msg = http.StatusServiceUnavailable, "local kv store is unavailable"
	case errors.Is(err, os.ErrNotExist):
		status, msg = http.StatusNotFound, "handoff file not found"
	case errors.Is(err, kvstore.ErrHandoffSourceLocked):
		status, msg = http.StatusConflict, "handoff file is still open for writing by another process"
	case errors.Is(err, kvstore.ErrHandoffSourceInvalid):
		status, msg = http.StatusUnprocessableEntity, "handoff file is not a kv store file"
	}
	if status == http.StatusInternalServerError {
		log.Errorf("kv handoff %s failed: %v", op, err)
	} else {
		log.Warnf("kv handoff %s rejected: %v", op, err)
	}
	c.JSON(status, gin.H{"error": msg})
}
