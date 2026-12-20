package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mimnix/needlectl/internal/api"
)

func TestCollectUploadFilesTakesFileArguments(t *testing.T) {
	dir := t.TempDir()
	path := writeUploadFixture(t, dir, "song.mp3")

	files, err := collectUploadFiles([]string{path})
	if err != nil {
		t.Fatalf("collectUploadFiles returned error: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(files))
	}
	if files[0].Name != "song.mp3" || files[0].Path != path {
		t.Errorf("file = %+v, want song.mp3 at %s", files[0], path)
	}
}

func TestCollectUploadFilesWalksDirectoriesInOrder(t *testing.T) {
	dir := t.TempDir()
	writeUploadFixture(t, dir, "b.mp3")
	writeUploadFixture(t, dir, "a.mp3")
	nested := filepath.Join(dir, "cd")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeUploadFixture(t, nested, "c.mp3")

	files, err := collectUploadFiles([]string{dir})
	if err != nil {
		t.Fatalf("collectUploadFiles returned error: %v", err)
	}

	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.Name)
	}
	want := []string{"a.mp3", "b.mp3", "c.mp3"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("names = %v, want %v", names, want)
	}
}

func TestCollectUploadFilesSkipsHiddenEntries(t *testing.T) {
	dir := t.TempDir()
	writeUploadFixture(t, dir, "song.mp3")
	writeUploadFixture(t, dir, ".hidden.mp3")

	hiddenDir := filepath.Join(dir, ".cache")
	if err := os.MkdirAll(hiddenDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeUploadFixture(t, hiddenDir, "junk.mp3")

	files, err := collectUploadFiles([]string{dir})
	if err != nil {
		t.Fatalf("collectUploadFiles returned error: %v", err)
	}
	if len(files) != 1 || files[0].Name != "song.mp3" {
		t.Errorf("files = %+v, want only song.mp3", files)
	}
}

func TestCollectUploadFilesRejectsMissingPaths(t *testing.T) {
	if _, err := collectUploadFiles([]string{filepath.Join(t.TempDir(), "absent")}); err == nil {
		t.Fatal("collectUploadFiles returned nil error, want a failure")
	}
}

func TestCollectUploadFilesRejectsEmptySelections(t *testing.T) {
	if _, err := collectUploadFiles([]string{t.TempDir()}); err == nil {
		t.Fatal("collectUploadFiles returned nil error, want a failure")
	}
}

func TestImportUploadCommandRequiresPaths(t *testing.T) {
	root := newRootCommand()
	root.SetArgs([]string{"import", "upload"})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})

	if err := root.Execute(); err == nil {
		t.Fatal("import upload without a path returned nil error, want a failure")
	}
}

func TestImportUploadDryRunWritesNothing(t *testing.T) {
	printer, out := testPrinter()

	err := printImportUploadDryRun(printer, []api.UploadFile{{Name: "song.mp3", Path: "/music/song.mp3"}})
	if err != nil {
		t.Fatalf("printImportUploadDryRun returned error: %v", err)
	}

	got := out.String()
	for _, want := range []string{"Dry run", "/music/song.mp3", "web UI"} {
		if !strings.Contains(got, want) {
			t.Errorf("dry run output %q does not contain %q", got, want)
		}
	}
	if strings.Contains(got, "--mb") {
		t.Errorf("dry run output %q still mentions the removed --mb flag", got)
	}
}

func TestImportUploadNoLongerOffersAMusicBrainzFlag(t *testing.T) {
	command := newImportUploadCommand(&globalOptions{})
	if command.Flags().Lookup("mb") != nil {
		t.Error("import upload still registers --mb, but DroppedNeedle v3 has no matching API")
	}
}

func TestNeedsReviewItemsCountsOnlyPendingDecisions(t *testing.T) {
	items := []api.ImportItem{
		{ID: 1, Status: api.ImportStatusImported},
		{ID: 2, Status: api.ImportStatusNeedsReview},
		{ID: 3, Status: api.ImportStatusProcessing},
		{ID: 4, Status: api.ImportStatusNeedsReview},
		{ID: 5, Status: api.ImportStatusDiscarded},
	}

	if got := needsReviewItems(items); got != 2 {
		t.Errorf("needsReviewItems = %d, want 2", got)
	}
	if got := needsReviewItems(nil); got != 0 {
		t.Errorf("needsReviewItems(nil) = %d, want 0", got)
	}
}

func TestSettledLabelReportsProgress(t *testing.T) {
	items := []api.ImportItem{
		{Status: api.ImportStatusImported},
		{Status: api.ImportStatusProcessing},
	}
	if got := settledLabel(items); got != "1 of 2 settled" {
		t.Errorf("settledLabel = %q, want \"1 of 2 settled\"", got)
	}
}

// writeUploadFixture creates a file inside dir and returns its path.
func writeUploadFixture(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestSplitUploadBatchesKeepsAtMost24FilesPerBatch(t *testing.T) {
	cases := []struct {
		count int
		want  []int
	}{
		{0, nil},
		{1, []int{1}},
		{24, []int{24}},
		{25, []int{24, 1}},
		{48, []int{24, 24}},
		{49, []int{24, 24, 1}},
	}

	for _, tc := range cases {
		files := make([]api.UploadFile, tc.count)
		for i := range files {
			files[i] = api.UploadFile{Name: fmt.Sprintf("%03d.mp3", i), Path: fmt.Sprintf("/music/%03d.mp3", i)}
		}

		batches := splitUploadBatches(files)
		if len(batches) != len(tc.want) {
			t.Fatalf("splitUploadBatches(%d files) returned %d batches, want %d", tc.count, len(batches), len(tc.want))
		}
		next := 0
		for i, batch := range batches {
			if len(batch) != tc.want[i] {
				t.Errorf("batch %d of %d files has %d files, want %d", i, tc.count, len(batch), tc.want[i])
			}
			for _, file := range batch {
				if file.Name != files[next].Name {
					t.Errorf("batch %d placed %q at %d, want %q in order", i, file.Name, next, files[next].Name)
				}
				next++
			}
		}
	}
}

func TestUploadImportBatchesSplits25FilesInto24And1(t *testing.T) {
	var batches [][]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("request is not multipart: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var names []string
		for _, header := range r.MultipartForm.File["files"] {
			names = append(names, header.Filename)
		}
		batches = append(batches, names)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{
			"id": fmt.Sprintf("job-%d", len(batches)), "upload_name": names[0],
		}); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	for i := 0; i < 25; i++ {
		writeUploadFixture(t, dir, fmt.Sprintf("%02d.mp3", i))
	}
	files, err := collectUploadFiles([]string{dir})
	if err != nil {
		t.Fatalf("collectUploadFiles returned error: %v", err)
	}

	client, err := api.New(server.URL, false)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	client.SetToken("tok-1")
	printer, _ := testPrinter()

	jobs, err := uploadImportBatches(context.Background(), printer, client, files)
	if err != nil {
		t.Fatalf("uploadImportBatches returned error: %v", err)
	}
	if len(jobs) != 2 || jobs[0].ID != "job-1" || jobs[1].ID != "job-2" {
		t.Fatalf("jobs = %+v, want job-1 and job-2", jobs)
	}
	if len(batches) != 2 {
		t.Fatalf("requests = %d, want 2", len(batches))
	}
	if len(batches[0]) != 24 || len(batches[1]) != 1 {
		t.Errorf("batch sizes = %d/%d, want 24/1", len(batches[0]), len(batches[1]))
	}
	if batches[0][0] != "00.mp3" || batches[1][0] != "24.mp3" {
		t.Errorf("batch boundaries = %q/%q, want 00.mp3 then 24.mp3", batches[0][0], batches[1][0])
	}
}

func TestCollectUploadFilesSkipsNonAudioFiles(t *testing.T) {
	dir := t.TempDir()
	writeUploadFixture(t, dir, "01- song.flac")
	writeUploadFixture(t, dir, "02- song.MP3")
	writeUploadFixture(t, dir, "cover.jpg")
	writeUploadFixture(t, dir, "notes.txt")
	writeUploadFixture(t, dir, "album.cue")
	writeUploadFixture(t, dir, "playlist.m3u")

	files, err := collectUploadFiles([]string{dir})
	if err != nil {
		t.Fatalf("collectUploadFiles returned error: %v", err)
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.Name)
	}
	want := []string{"01- song.flac", "02- song.MP3"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("names = %v, want %v", names, want)
	}
}

func TestCollectUploadFilesSkipsNonAudioArguments(t *testing.T) {
	dir := t.TempDir()
	song := writeUploadFixture(t, dir, "song.mp3")
	cover := writeUploadFixture(t, dir, "cover.jpg")

	files, err := collectUploadFiles([]string{cover, song})
	if err != nil {
		t.Fatalf("collectUploadFiles returned error: %v", err)
	}
	if len(files) != 1 || files[0].Path != song {
		t.Fatalf("files = %+v, want only song.mp3", files)
	}
}

func TestCollectUploadFilesRejectsDirectoriesWithOnlyNonAudioFiles(t *testing.T) {
	dir := t.TempDir()
	writeUploadFixture(t, dir, "cover.jpg")
	writeUploadFixture(t, dir, "notes.txt")

	if _, err := collectUploadFiles([]string{dir}); err == nil {
		t.Fatal("collectUploadFiles returned nil error for a folder without audio, want a failure")
	}
}

func TestCollectUploadFilesKeepsSupportedUploadTypes(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"a.flac", "b.mp3", "c.ogg", "d.oga", "e.opus",
		"f.m4a", "g.m4b", "h.mp4", "i.aac", "j.wav", "k.wave", "l.ZIP",
	}
	for _, name := range names {
		writeUploadFixture(t, dir, name)
	}

	files, err := collectUploadFiles([]string{dir})
	if err != nil {
		t.Fatalf("collectUploadFiles returned error: %v", err)
	}
	if len(files) != len(names) {
		t.Fatalf("files = %d, want %d", len(files), len(names))
	}
	for _, file := range files {
		if !isUploadableFile(file.Name) {
			t.Errorf("collected unsupported file %q", file.Name)
		}
	}
	if isUploadableFile("cover.jpg") || isUploadableFile("a.wma") || isUploadableFile("a.txt") {
		t.Error("isUploadableFile accepted an unsupported extension")
	}
}
