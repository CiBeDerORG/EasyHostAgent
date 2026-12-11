package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/CiBeDerORG/EasyHostAgent/internal/auth"
	"github.com/CiBeDerORG/EasyHostAgent/internal/market"
	"github.com/CiBeDerORG/EasyHostAgent/internal/pairing"
)

func registerMarket(mux *http.ServeMux, agentID string, store *pairing.Store, apps *market.Service) {
	mux.Handle("POST /v1/apps/{action}", auth.RequireController(agentID, store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			sendError(w, 415, "content_type", "需要 JSON")
			return
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
		d.DisallowUnknownFields()
		decode := func(v any) bool { return d.Decode(v) == nil && d.Decode(&struct{}{}) == io.EOF }
		controller := r.Header.Get("X-EHA-Controller-ID")
		name := r.PathValue("action")
		if name == "install_result" {
			// 初始化凭据只从单应用的私密查询返回，不进入普通任务状态。
			w.Header().Set("Cache-Control", "no-store")
			var req market.Ref
			if !decode(&req) {
				sendError(w, 400, "invalid_request", "应用标识无效")
				return
			}
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			authorized := func() bool { return store.Authorized(controller, agentID, token) }
			result, err := apps.QueryInstallResult(r.Context(), controller, req, authorized)
			if err != nil {
				status, code := marketActionError(err)
				if errors.Is(err, market.ErrInstallResultUnsupported) {
					status, code = http.StatusNotFound, "app_action"
				}
				sendError(w, status, code, err.Error())
				return
			}
			sendJSON(w, result)
			return
		}
		if name == "port_config" || name == "configure_ports" {
			w.Header().Set("Cache-Control", "no-store")
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			authorized := func() bool { return store.Authorized(controller, agentID, token) }
			var result any
			var err error
			if name == "port_config" {
				var req market.Ref
				if !decode(&req) {
					sendError(w, 400, "invalid_request", "应用标识无效")
					return
				}
				result, err = apps.QueryPortConfig(r.Context(), controller, req, authorized)
			} else {
				var req market.PortConfigRequest
				if !decode(&req) {
					sendError(w, 400, "invalid_request", "端口配置参数无效")
					return
				}
				result, err = apps.ConfigurePorts(r.Context(), controller, req, authorized)
			}
			if err != nil {
				status, code := marketActionError(err)
				sendError(w, status, code, err.Error())
				return
			}
			sendJSON(w, result)
			return
		}
		if name == "status" {
			var req struct {
				Apps           []market.Ref `json:"apps"`
				IncludeManaged bool         `json:"include_managed"`
				OperationID    string       `json:"operation_id"`
			}
			if !decode(&req) {
				sendError(w, 400, "invalid_request", "应用列表无效")
				return
			}
			if req.OperationID != "" {
				rows, err := apps.OperationStatus(req.OperationID, req.Apps, req.IncludeManaged)
				if err != nil {
					sendError(w, 400, "app_status", err.Error())
					return
				}
				sendJSON(w, map[string]any{"apps": rows})
				return
			}
			rows, err := apps.Status(r.Context(), controller, req.Apps, req.IncludeManaged)
			if err != nil {
				sendError(w, 400, "app_status", err.Error())
				return
			}
			sendJSON(w, map[string]any{"apps": rows})
			return
		}
		if name != "install" && name != "update" && name != "uninstall" && name != "adopt" && name != "force_update" {
			http.NotFound(w, r)
			return
		}
		var req market.Request
		if !decode(&req) {
			sendError(w, 400, "invalid_request", "应用操作参数无效")
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		authorized := func() bool { return store.Authorized(controller, agentID, token) }
		var rec market.Record
		var err error
		if req.NativeInstaller != "" && name != "install" {
			sendError(w, 422, "app_action", "原生安装器只支持安装")
			return
		}
		if name == "adopt" {
			rec, err = apps.Adopt(r.Context(), controller, req, authorized)
		} else if name == "force_update" {
			rec, err = apps.ForceUpdate(r.Context(), controller, req, authorized)
		} else {
			rec, err = apps.Start(r.Context(), controller, name, req, authorized)
		}
		if err != nil {
			status, code := marketActionError(err)
			sendError(w, status, code, err.Error())
			return
		}
		sendJSON(w, rec)
	})))
}

func marketActionError(err error) (int, string) {
	switch {
	case errors.Is(err, market.ErrDenied):
		return http.StatusForbidden, "app_action"
	case errors.Is(err, market.ErrBusy):
		return http.StatusConflict, "app_busy"
	case errors.Is(err, market.ErrConflict):
		return http.StatusConflict, "app_conflict"
	default:
		return http.StatusUnprocessableEntity, "app_action"
	}
}
