// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/OpenNSW/core/cors"
	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/staticdata"
	"github.com/OpenNSW/core/telemetry"

	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/cases"
	"github.com/OpenNSW/core/platform/catalog"
	"github.com/OpenNSW/core/platform/profile"
	"github.com/OpenNSW/core/platform/profile/company"
	nswstorage "github.com/OpenNSW/core/platform/storage"
	"github.com/OpenNSW/core/platform/systemlog"
	"github.com/OpenNSW/core/platform/tasks"
	"github.com/OpenNSW/core/platform/workflowadmin"
)

type healthResponse struct {
	Status              string   `json:"status"`
	Service             string   `json:"service"`
	Version             string   `json:"version"`
	UnhealthyComponents []string `json:"unhealthy_components,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func mountHealthRoute(mux *http.ServeMux, serviceName, serviceVersion string, checks []healthCheckEntry) {
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		var unhealthy []string
		for _, c := range checks {
			if err := c.check(r.Context()); err != nil {
				unhealthy = append(unhealthy, c.name)
			}
		}
		if len(unhealthy) > 0 {
			writeJSON(w, http.StatusServiceUnavailable, healthResponse{
				Status:              "error",
				Service:             serviceName,
				Version:             serviceVersion,
				UnhealthyComponents: unhealthy,
			})
			return
		}
		writeJSON(w, http.StatusOK, healthResponse{
			Status:  "ok",
			Service: serviceName,
			Version: serviceVersion,
		})
	})
}

type sharedHandlers struct {
	task          *tasks.HTTPHandler
	workflowAdmin *workflowadmin.Handler
	staticData    *staticdata.Handler
	profile       *profile.Handler
	files         *nswstorage.FileHandler
	company       *company.Handler
	companyWrite  *company.Handler
	payment       *payment.HTTPHandler
}

func mountSharedRoutes(mux *http.ServeMux, h sharedHandlers, auth RouteAuth, sc Scopes) {
	mux.Handle("GET /api/v1/tasks/{id}", auth.Require(sc.TaskRead, auth.TaskAuthz(http.HandlerFunc(h.task.HandleGetTask))))
	mux.Handle("POST /api/v1/tasks/{id}/steps/{stepId}", auth.Require(sc.TaskWrite, auth.TaskAuthz(http.HandlerFunc(h.task.HandleCompleteTaskStep))))
	mux.Handle("PUT /api/v1/tasks/{id}/steps/{stepId}/draft", auth.Require(sc.TaskWrite, auth.TaskAuthz(http.HandlerFunc(h.task.HandleSaveDraft))))
	mux.Handle("POST /api/v1/callbacks/{token}", auth.Require(sc.TaskWrite, auth.TaskAuthz(http.HandlerFunc(h.task.HandleCompleteTaskStepByToken))))
	mux.Handle("POST /api/v1/tasks/{id}/claim", auth.Require(sc.TaskWrite, auth.TaskAuthz(http.HandlerFunc(h.task.HandleClaimTask))))
	mux.Handle("POST /api/v1/tasks/{id}/release", auth.Require(sc.TaskWrite, auth.TaskAuthz(http.HandlerFunc(h.task.HandleReleaseTask))))

	mux.Handle("GET /api/v1/admin/cases/{id}", auth.Require(sc.AdminRead, http.HandlerFunc(h.workflowAdmin.HandleGetCase)))
	mux.Handle("GET /api/v1/admin/workflows/{id}/engine-status", auth.Require(sc.AdminRead, http.HandlerFunc(h.workflowAdmin.HandleGetWorkflowEngineStatus)))
	mux.Handle("GET /api/v1/admin/task/{id}/engine-status", auth.Require(sc.AdminRead, http.HandlerFunc(h.workflowAdmin.HandleGetTaskWorkflowEngineStatus)))
	mux.Handle("POST /api/v1/admin/workflows/{id}/steps/{stepId}/resolve", auth.Require(sc.AdminWrite, http.HandlerFunc(h.workflowAdmin.HandleResolveAdminIntervention)))
	mux.Handle("POST /api/v1/admin/task/{id}/steps/{stepId}/resolve", auth.Require(sc.AdminWrite, http.HandlerFunc(h.workflowAdmin.HandleResolveTaskWorkflowAdminIntervention)))
	mux.Handle("POST /api/v1/admin/workflows/{id}/steps/{stepId}/force-park", auth.Require(sc.AdminWrite, http.HandlerFunc(h.workflowAdmin.HandleForceParkTaskNode)))
	mux.Handle("POST /api/v1/admin/task/{id}/steps/{stepId}/force-park", auth.Require(sc.AdminWrite, http.HandlerFunc(h.workflowAdmin.HandleForceParkTaskWorkflowStep)))

	mux.Handle("GET /api/v1/static-data/{id}", auth.Require(sc.TaskRead, http.HandlerFunc(h.staticData.HandleGet)))
	mux.Handle("GET /api/v1/users/me", auth.Require(sc.ProfileRead, http.HandlerFunc(h.profile.HandleGetProfile)))

	mux.Handle(nswstorage.UploadRoute, auth.Require(sc.StorageWrite, http.HandlerFunc(h.files.Upload)))
	mux.Handle(nswstorage.DownloadRoute, auth.Require(sc.StorageRead, http.HandlerFunc(h.files.Download)))
	if h.files.HasMachineUploads() {
		mux.Handle(nswstorage.InternalUploadRoute, auth.Require(sc.StorageInternalWrite, http.HandlerFunc(h.files.InternalUpload)))
	}

	if h.company != nil {
		mux.Handle("GET /api/v1/companies", auth.Require(sc.CompanyRead, http.HandlerFunc(h.company.HandleGetCompanies)))
	}
	if h.companyWrite != nil {
		mux.Handle("POST /api/v1/companies", auth.Require(sc.CompanyWrite, http.HandlerFunc(h.companyWrite.HandleCreateCompany)))
		mux.Handle("PATCH /api/v1/companies/{id}", auth.Require(sc.CompanyWrite, http.HandlerFunc(h.companyWrite.HandleUpdateCompany)))
	}
	if h.payment != nil {
		mux.Handle("POST /api/v1/payments/{gatewayId}/webhook", auth.Require(sc.PaymentWebhookProcess, http.HandlerFunc(h.payment.HandleWebhook)))
		mux.Handle("POST /api/v1/payments/{gatewayId}/validate", auth.Require(sc.PaymentWebhookValidate, http.HandlerFunc(h.payment.HandleValidateReference)))
	}
}

func mountCaseRoutes(
	mux *http.ServeMux,
	casesService *cases.Service,
	cat *catalog.Catalog,
	auth RouteAuth,
	sc Scopes,
) {
	caseHandler := cases.NewCaseHandler(casesService, cat.Roles)
	mux.Handle("GET /api/v1/cases", auth.Require(sc.CaseRead, http.HandlerFunc(caseHandler.HandleListCases)))
	mux.Handle("GET /api/v1/cases/{id}", auth.Require(sc.CaseRead, http.HandlerFunc(caseHandler.HandleGetCase)))
}

func mountClientFlowRoutes(
	mux *http.ServeMux,
	flows *caseflow.Service,
	clientFlows caseflow.ClientFlows,
	varNames caseflow.VarNames,
	cat *catalog.Catalog,
	maxRequestBytes int64,
	auth RouteAuth,
	sc Scopes,
) error {
	var handlerOpts []caseflow.ClientHandlerOption
	if varNames != (caseflow.VarNames{}) {
		handlerOpts = append(handlerOpts, caseflow.WithVarNames(varNames))
	}
	start, err := caseflow.NewClientHandler(flows, clientFlows, cat.Clients, maxRequestBytes, handlerOpts...)
	if err != nil {
		return fmt.Errorf("failed to build the client flow handler: %w", err)
	}
	mux.Handle("POST /api/v1/internal/cases/{caseId}/flows", auth.Require(sc.WorkflowInject, http.HandlerFunc(start.HandleStart)))
	return nil
}

func wrapHTTPHandler(tel *telemetry.Provider, operation string, corsCfg *cors.Config, mux *http.ServeMux, skipTraces func(*http.Request) bool) http.Handler {
	var opts []telemetry.HandlerOption
	if skipTraces != nil {
		opts = append(opts, telemetry.WithSkipTracesFunc(skipTraces))
	}
	return tel.Handler(
		operation,
		systemlog.Middleware(slog.Default())(cors.CORS(corsCfg)(telemetry.Routes(systemlog.CaptureRoute(mux)))),
		opts...,
	)
}
