// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/OpenNSW/core/remote"
)

// SOAPInterpreter adapts a domain to the generic SOAP-call plugin: it builds
// the SOAP envelope from the task inputs and interprets the raw response into
// a record state plus fields to record into the output namespace.
type SOAPInterpreter interface {
	// BuildEnvelope returns the SOAP envelope XML for the operation, derived
	// from the task's mapped inputs. An error means the request cannot even be
	// built (e.g. an incomplete document); the plugin then skips the call and
	// hands the error straight to Interpret, so user-facing prose stays in the
	// domain.
	BuildEnvelope(operation string, inputs map[string]any) (string, error)

	// Interpret turns the call outcome into a record state ("" leaves the
	// state unchanged) and the fields to record into the output namespace.
	// callErr is the build or transport error (nil on success); resp is the
	// raw response, nil when the call never happened. A non-2xx status arrives
	// here as a response, not an error — SOAP faults carry meaningful bodies.
	Interpret(operation string, callErr error, resp *remote.RawResponse) (state string, out map[string]any)
}

// SOAPCallPlugin posts a SOAP envelope to a configured service and records the
// outcome. Transport (endpoint, timeout, mTLS client certificate) is resolved
// by remote.Manager from the services registry; envelope building and response
// interpretation are delegated to a SOAPInterpreter, so the plugin itself is
// domain-agnostic. It is an auto plugin: it always returns nil so the workflow
// advances, and the interpreter's recorded flags drive the gateways.
type SOAPCallPlugin struct {
	manager     *remote.Manager
	interpreter SOAPInterpreter
}

// NewSOAPCallPlugin creates a new SOAPCallPlugin bound to an interpreter.
func NewSOAPCallPlugin(manager *remote.Manager, interp SOAPInterpreter) TaskPlugin {
	return &SOAPCallPlugin{manager: manager, interpreter: interp}
}

// SOAPCallConfig holds properties decoded from the TaskTemplate's JSON
// configuration.
type SOAPCallConfig struct {
	ServiceID  string `json:"service_id"`
	Operation  string `json:"operation"`
	Path       string `json:"path,omitempty"`        // relative to the service URL; "" posts to the service URL itself
	SOAPAction string `json:"soap_action,omitempty"` // SOAP 1.1 action; quoted automatically, "" sends SOAPAction: ""
}

func (p *SOAPCallPlugin) Execute(ctx PluginContext, configRaw json.RawMessage) error {
	if ctx.Record == nil {
		return Permanent(ErrorTypeInput, fmt.Errorf("soap_call: task record is required"))
	}
	if p.manager == nil {
		return Permanent(ErrorTypeConfig, fmt.Errorf("soap_call: remote manager is not initialized"))
	}
	if p.interpreter == nil {
		return Permanent(ErrorTypeConfig, fmt.Errorf("soap_call: interpreter is not initialized"))
	}

	var cfg SOAPCallConfig
	if len(configRaw) > 0 && string(configRaw) != "null" {
		if err := json.Unmarshal(configRaw, &cfg); err != nil {
			return Permanent(ErrorTypeConfig, fmt.Errorf("soap_call: invalid config: %w", err))
		}
	}
	if cfg.ServiceID == "" {
		return Permanent(ErrorTypeConfig, fmt.Errorf("soap_call: service_id is required"))
	}

	var resp *remote.RawResponse
	envelope, envelopeErr := p.interpreter.BuildEnvelope(cfg.Operation, ctx.Inputs)
	callErr := envelopeErr
	if callErr == nil {
		req := remote.Request{
			Method: http.MethodPost,
			Path:   cfg.Path,
			Body: remote.RawBody{
				Data:        []byte(envelope),
				ContentType: "text/xml; charset=utf-8",
			},
			Headers: map[string]string{"SOAPAction": quoteSOAPAction(cfg.SOAPAction)},
		}
		resp, callErr = p.manager.CallRaw(ctx.Context, cfg.ServiceID, req)
	}

	state, out := p.interpreter.Interpret(cfg.Operation, callErr, resp)
	if out == nil {
		out = map[string]any{}
	}
	// Replace the namespace wholesale so stale keys from a prior loop
	// iteration never leak into this outcome.
	if ns := ctx.OutputNamespace; ns != "" {
		if ctx.Record.Data == nil {
			ctx.Record.Data = map[string]any{}
		}
		ctx.Record.Data[ns] = out
	}
	if state != "" {
		ctx.Record.State = state
	}

	if callErr != nil {
		// The record carries the error's kind, not its text: a transport
		// error's text can hold the full URL, query string included.
		errType := "build"
		if envelopeErr == nil {
			errType = soapErrorType(callErr)
		}
		slog.ErrorContext(ctx.Context, "soap_call: call failed", "task_id", ctx.Record.TaskID, "service_id", cfg.ServiceID, "operation", cfg.Operation,
			"http.request.method", http.MethodPost, "url.path", soapPath(cfg.Path), "error.type", errType)
	} else {
		slog.InfoContext(ctx.Context, "soap_call: call completed", "task_id", ctx.Record.TaskID, "service_id", cfg.ServiceID, "operation", cfg.Operation, "status", rawStatus(resp))
	}
	return nil
}

// soapErrorType names the kind of a failed send. A non-2xx answer is a
// response, not an error, so it never reaches here.
func soapErrorType(err error) string {
	switch {
	case errors.Is(err, remote.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, remote.ErrRequestFailed):
		return "transport"
	default:
		return "_OTHER"
	}
}

// soapPath is the path of the configured path or absolute URL, without any
// query string, fragment, scheme, host or userinfo, since those can carry
// credentials. An absolute URL that does not parse yields "".
func soapPath(path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		u, err := url.Parse(path)
		if err != nil {
			return ""
		}
		return u.Path
	}
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		return path[:i]
	}
	return path
}

func rawStatus(resp *remote.RawResponse) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

// quoteSOAPAction wraps the action in the double quotes SOAP 1.1 requires —
// an empty action is sent as SOAPAction: "" — leaving an already-quoted
// config value untouched.
func quoteSOAPAction(action string) string {
	if len(action) >= 2 && action[0] == '"' && action[len(action)-1] == '"' {
		return action
	}
	return `"` + action + `"`
}
