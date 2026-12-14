package auth

import (
	"strconv"
	"strings"

	"context"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// applyWebTextImagePlan decides, before the first account selection, how a
// codex web-text request sends its images, and pins the decision on the
// logical request. A request whose images go out as a zip attachment is
// restricted to paid Codex accounts through a request-private copy of
// opts.Metadata: the caller's map is never written, so a reused Options value
// cannot carry the restriction to another request. A later entry of the same
// logical request keeps the first decision.
func applyWebTextImagePlan(ctx context.Context, providers []string, model string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) cliproxyexecutor.Options {
	if !hasCodexProvider(providers) || !IsCodexWebTextModel(model) {
		return opts
	}
	plan, pinned := cliproxyexecutor.WebTextImagePlanPinned(ctx)
	if !pinned {
		original := opts.ClientRequestBody
		if len(original) == 0 {
			original = req.Payload
		}
		planned, ok := cliproxyexecutor.PlanWebTextImages(thinking.ParseSuffix(model).ModelName, opts.SourceFormat.String(), original)
		if !ok {
			return opts
		}
		plan = cliproxyexecutor.PinWebTextImagePlan(ctx, planned)
	}
	meta := make(map[string]any, len(opts.Metadata)+1)
	for key, value := range opts.Metadata {
		meta[key] = value
	}
	if plan.Zip {
		meta[cliproxyexecutor.RequirePaidCodexAuthMetadataKey] = true
	} else {
		delete(meta, cliproxyexecutor.RequirePaidCodexAuthMetadataKey)
	}
	opts.Metadata = meta
	return opts
}

func requirePaidCodexAuthFromMetadata(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	switch val := meta[cliproxyexecutor.RequirePaidCodexAuthMetadataKey].(type) {
	case bool:
		return val
	case string:
		parsed, errParse := strconv.ParseBool(strings.TrimSpace(val))
		return errParse == nil && parsed
	default:
		return false
	}
}

// isPaidCodexAuth reports a Codex credential with a known plan other than
// free. A credential without plan metadata is not paid.
func isPaidCodexAuth(auth *Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return IsPaidCodexPlan(auth.Attributes["plan_type"])
}

// IsPaidCodexPlan reports whether planType is a known plan other than free.
func IsPaidCodexPlan(planType string) bool {
	planType = strings.TrimSpace(planType)
	return planType != "" && !strings.EqualFold(planType, "free")
}
