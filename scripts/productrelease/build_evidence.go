package main

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

var binderCodes = []string{"ok", "binder_invalid_arguments", "binder_source_invalid", "binder_artifact_invalid", "binder_artifact_read_failed", "binder_generated_source_failed", "binder_toolchain_compile_failed", "binder_worktree_dirty", "binder_compile_failed", "binder_leak_detected", "binder_cleanup_failed", "binder_output_failed", "binder_evidence_failed", "binder_internal_failed"}

type releaseBinderEvidence struct {
	SHA256   string `json:"binder_sha256"`
	Profiles string `json:"profiles"`
	Compile  struct {
		OK   bool   `json:"ok"`
		Code string `json:"code"`
	} `json:"compile"`
	LeakCount *int64 `json:"leak_count"`
	Cleanup   struct {
		Raw     bool `json:"raw_artifacts_removed"`
		Private bool `json:"private_root_removed"`
	} `json:"cleanup"`
}

func lowerHex(value string, size int) bool {
	if len(value) != size {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
func parseBinderEvidence(raw []byte) (releaseBinderEvidence, error) {
	var e releaseBinderEvidence
	unreadable := failure("binder_evidence_unreadable", nil)
	if len(raw) == 0 || len(raw) > 4096 || json.Unmarshal(raw, &e) != nil {
		return e, unreadable
	}
	canonical, err := json.Marshal(e)
	if err != nil || !bytes.Equal(raw, append(canonical, '\n')) {
		return e, unreadable
	}
	if e.SHA256 != "" && !lowerHex(e.SHA256, 64) {
		return e, unreadable
	}
	if e.LeakCount != nil && *e.LeakCount < 0 {
		return e, unreadable
	}
	known := false
	for _, code := range binderCodes {
		if code == e.Compile.Code {
			known = true
		}
	}
	if !known {
		return e, unreadable
	}
	if e.Profiles != "" {
		parts := strings.Split(e.Profiles, ";")
		if !sort.StringsAreSorted(parts) {
			return e, unreadable
		}
		grammar := regexp.MustCompile(`^[a-z0-9:.-]+/[a-z0-9:.-]+@[a-z0-9:.-]+$`)
		for i, part := range parts {
			if !grammar.MatchString(part) || i > 0 && parts[i-1] == part {
				return e, unreadable
			}
		}
	}
	return e, nil
}
func checkBinderEvidence(r buildResult, runErr error) error {
	e, err := parseBinderEvidence(r.stdout)
	if err != nil {
		return err
	}
	if runErr != nil {
		if e.Compile.OK || e.Compile.Code == "ok" || string(r.stderr) != "w8binder: "+e.Compile.Code+"\n" {
			return failure("binder_evidence_inconsistent", nil)
		}
		return failure(e.Compile.Code, nil)
	}
	if len(r.stderr) != 0 || !e.Compile.OK || e.Compile.Code != "ok" || !lowerHex(e.SHA256, 64) || e.Profiles == "" ||
		e.LeakCount == nil || *e.LeakCount != 0 || !e.Cleanup.Raw || !e.Cleanup.Private {
		return failure("binder_evidence_inconsistent", nil)
	}
	return nil
}
