package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mimnix/needlectl/internal/api"
	"github.com/mimnix/needlectl/internal/output"
)

func TestTagEditModeMapsTheFlag(t *testing.T) {
	cases := map[string]string{
		renameModeSaveOverride: api.TagEditModeSaveOverride,
		renameModeWriteOnce:    api.TagEditModeWriteOnce,
	}
	for flag, want := range cases {
		got, err := tagEditMode(flag)
		if err != nil {
			t.Fatalf("tagEditMode(%q) returned error: %v", flag, err)
		}
		if got != want {
			t.Errorf("tagEditMode(%q) = %q, want %q", flag, got, want)
		}
	}

	if _, err := tagEditMode("nonsense"); err == nil {
		t.Error("tagEditMode(nonsense) returned nil error, want a failure")
	}
}

func TestPreviewBlocker(t *testing.T) {
	ready := &api.ManagementPreview{
		State: "ready", ReadyForConfirmation: true,
		OperationRowRevision: []byte("7"),
	}
	if err := previewBlocker(ready); err != nil {
		t.Errorf("ready preview reported a blocker: %v", err)
	}

	cases := map[string]*api.ManagementPreview{
		"missing preview": nil,
		"expired":         {Expired: true, ReadyForConfirmation: true, OperationRowRevision: []byte("7")},
		"stale":           {Stale: true, StaleReasons: []string{"album changed"}, ReadyForConfirmation: true, OperationRowRevision: []byte("7")},
		"no revision":     {ReadyForConfirmation: true},
		"not ready":       {State: "validating", OperationRowRevision: []byte("7")},
	}
	for name, preview := range cases {
		if err := previewBlocker(preview); err == nil {
			t.Errorf("%s: previewBlocker returned nil, want a blocker", name)
		}
	}
}

func TestPreviewBlockerMentionsStaleReasons(t *testing.T) {
	preview := &api.ManagementPreview{
		Stale: true, StaleReasons: []string{"album revision moved", "settings changed"},
	}
	err := previewBlocker(preview)
	if err == nil || !strings.Contains(err.Error(), "album revision moved") {
		t.Errorf("blocker = %v, want it to include the stale reasons", err)
	}
}

func TestLoadTagEditorAllowsAnUnmatchedAlbum(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/library/management/tracks/t-1/tag-editor" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"local_track_id": "t-1",
			"local_album_id": "a-1",
			"settings_revision": "sr-1",
			"policy_revision": "pr-1",
			"accepted_identity": false,
			"identity_reason": "IDENTITY_NOT_ACCEPTED",
			"fields": [{"field_name": "album", "scope": "album", "cardinality": "scalar", "current_value": "Elza"}]
		}`))
	}))
	defer server.Close()

	client, err := api.New(server.URL, false)
	if err != nil {
		t.Fatalf("api.New returned error: %v", err)
	}
	cmd := newRootCommand()
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	printer := output.New(&out, &out, output.Options{})

	editor, err := loadTagEditor(cmd, printer, client, "album Elza", "t-1")
	if err != nil {
		t.Fatalf("loadTagEditor returned error: %v", err)
	}
	if editor.AcceptedIdentity {
		t.Error("AcceptedIdentity = true, want false")
	}
	if !strings.Contains(out.String(), "local tags") {
		t.Errorf("output %q does not mention local tags", out.String())
	}
}

func TestPrintTagRenamePreviewShowsTheChange(t *testing.T) {
	var buffer bytes.Buffer
	printer := output.New(&buffer, &buffer, output.Options{})

	printTagRenamePreview(printer, tagRename{
		Label: "album", Subject: "Elza", ID: "a1",
		Current: "Elza", New: "Elza (Deluxe)", Mode: renameModeSaveOverride,
	}, &api.PreviewRef{JobID: "job-1"})

	got := buffer.String()
	for _, want := range []string{"Elza", "Elza (Deluxe)", renameModeSaveOverride, "job-1"} {
		if !strings.Contains(got, want) {
			t.Errorf("preview %q does not contain %q", got, want)
		}
	}
}

func TestConfirmTagRenameRefusesWithoutATerminal(t *testing.T) {
	cmd := newRootCommand()
	cmd.SetIn(bytes.NewReader(nil))
	cmd.SetOut(&bytes.Buffer{})

	_, err := confirmTagRename(cmd, output.New(&bytes.Buffer{}, &bytes.Buffer{}, output.Options{}), tagRename{
		Current: "Elza", New: "Elza (Deluxe)", Warning: "writes the tags",
	})
	if err == nil || !strings.Contains(err.Error(), "refusing to rename") {
		t.Errorf("confirmTagRename error = %v, want the non-interactive refusal", err)
	}
}

func TestWaitForManagementPreviewPollsUntilReady(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/api/v3/library/management/previews/job-1" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if requests <= 2 {
			_, _ = w.Write([]byte(`{"job_id":"job-1","state":"queued"}`))
			return
		}
		_, _ = w.Write([]byte(`{"job_id":"job-1","state":"ready","ready_for_confirmation":true,"operation_row_revision":7}`))
	}))
	defer server.Close()

	client, err := api.New(server.URL, false)
	if err != nil {
		t.Fatalf("api.New returned error: %v", err)
	}

	preview, err := waitForManagementPreview(context.Background(), client, "job-1",
		&api.ManagementPreview{JobID: "job-1", State: "queued"})
	if err != nil {
		t.Fatalf("waitForManagementPreview returned error: %v", err)
	}
	if preview.State != "ready" || !preview.ReadyForConfirmation {
		t.Errorf("preview = %+v, want the ready state", preview)
	}
	if requests != 3 {
		t.Errorf("polled the server %d times, want 3", requests)
	}
	if err := previewBlocker(preview); err != nil {
		t.Errorf("the polled preview reported a blocker: %v", err)
	}
}

func TestWaitForManagementPreviewReturnsAReadyPreviewImmediately(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a ready preview must not be polled again")
	}))
	defer server.Close()

	client, err := api.New(server.URL, false)
	if err != nil {
		t.Fatalf("api.New returned error: %v", err)
	}

	ready := &api.ManagementPreview{
		State: "succeeded", ReadyForConfirmation: true, OperationRowRevision: []byte("7"),
	}
	preview, err := waitForManagementPreview(context.Background(), client, "job-1", ready)
	if err != nil {
		t.Fatalf("waitForManagementPreview returned error: %v", err)
	}
	if preview != ready {
		t.Errorf("preview = %+v, want the one passed in", preview)
	}
}

func TestWaitForManagementPreviewReturnsTerminalStatesForTheBlocker(t *testing.T) {
	client, err := api.New("http://localhost:1234", false)
	if err != nil {
		t.Fatalf("api.New returned error: %v", err)
	}

	preview, err := waitForManagementPreview(context.Background(), client, "job-1",
		&api.ManagementPreview{State: "validating"})
	if err != nil {
		t.Fatalf("waitForManagementPreview returned error: %v", err)
	}
	if preview.State != "validating" {
		t.Errorf("state = %q, want validating", preview.State)
	}
	if err := previewBlocker(preview); err == nil {
		t.Error("a validating preview should still be blocked")
	}
}
