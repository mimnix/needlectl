package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mimnix/needlectl/internal/api"
	"github.com/mimnix/needlectl/internal/output"
	"github.com/spf13/cobra"
)

// DroppedNeedle rejects drop import requests that carry 25 or more files, so
// uploads are split into batches of at most 24 files.
const uploadBatchSize = 24

type importUploadOptions struct {
	wait    bool
	timeout time.Duration
	dryRun  bool
}

func newImportUploadCommand(opts *globalOptions) *cobra.Command {
	input := importUploadOptions{}

	cmd := &cobra.Command{
		Use:   "upload <path>...",
		Short: "Upload files to DroppedNeedle's drop import",
		Long: `Upload audio files to DroppedNeedle's drop import.

DroppedNeedle identifies the files itself and reports how each group ended up.
Entries it cannot identify are left in the "needs_review" state; DroppedNeedle v3
dropped the API for resolving them, so they have to be decided in its web UI.

Directories are walked recursively; hidden files and directories are skipped, as
are files that are neither audio nor a .zip archive, so cover art and other
extras do not get in the way.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runImportUpload(cmd, opts, args, input)
		},
	}

	cmd.Flags().BoolVar(&input.wait, "wait", true, "wait for DroppedNeedle to finish identifying the uploaded files")
	cmd.Flags().DurationVar(&input.timeout, "timeout", 5*time.Minute, "how long to wait for identification")
	cmd.Flags().BoolVar(&input.dryRun, "dry-run", false, "show what would be uploaded without doing it")

	return cmd
}

func runImportUpload(cmd *cobra.Command, opts *globalOptions, paths []string, input importUploadOptions) error {
	printer := opts.printer()

	files, err := collectUploadFiles(paths)
	if err != nil {
		return err
	}

	if input.dryRun {
		return printImportUploadDryRun(printer, files)
	}

	cfg, err := opts.loadConfig(printer)
	if err != nil {
		return err
	}

	printer.Step("Uploading %s to %s", output.CountLabel(len(files), "file"), strings.TrimRight(cfg.Server, "/"))
	client, err := api.New(cfg.Server, cfg.InsecureSkipVerify)
	if err != nil {
		return err
	}
	if _, err := client.Login(cmd.Context(), cfg.Username, cfg.Password); err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}

	jobs, err := uploadImportBatches(cmd.Context(), printer, client, files)
	if err != nil {
		return err
	}

	if input.wait {
		printer.Step("Waiting for DroppedNeedle to identify the files")
		for i, job := range jobs {
			jobs[i], err = waitForImportJob(cmd.Context(), printer, client, job.ID, input.timeout)
			if err != nil {
				return err
			}
		}
	}

	review := 0
	for _, job := range jobs {
		if len(jobs) > 1 {
			printer.Info("job %s  %s", importJobLabel(job.ID), settledLabel(job.Items))
		}
		printImportItems(printer, job.Items)
		review += needsReviewItems(job.Items)
	}

	if review > 0 {
		printer.Warn("%s still need review; DroppedNeedle v3 has no API to resolve them, use its web UI",
			output.CountLabel(review, "entry"))
	}
	return nil
}

// uploadImportBatches sends files to the drop import in requests small enough
// for the server to accept, returning one job per request.
func uploadImportBatches(ctx context.Context, printer *output.Printer, client *api.Client, files []api.UploadFile) ([]*api.ImportJob, error) {
	batches := splitUploadBatches(files)
	jobs := make([]*api.ImportJob, 0, len(batches))

	for i, batch := range batches {
		if len(batches) > 1 {
			printer.Step("Uploading batch %d/%d (%s)", i+1, len(batches), output.CountLabel(len(batch), "file"))
		}
		job, err := client.UploadImportFiles(ctx, batch)
		if err != nil {
			if len(batches) > 1 {
				return nil, fmt.Errorf("upload failed for batch %d/%d: %w", i+1, len(batches), err)
			}
			return nil, fmt.Errorf("upload failed: %w", err)
		}
		jobs = append(jobs, job)
		if len(batches) > 1 {
			printer.Success("Uploaded batch %d/%d as job %s from %s",
				i+1, len(batches), importJobLabel(job.ID), job.UploadName)
		} else {
			printer.Success("Uploaded as job %s from %s", importJobLabel(job.ID), job.UploadName)
		}
	}
	return jobs, nil
}

// splitUploadBatches divides files into batches of at most uploadBatchSize.
func splitUploadBatches(files []api.UploadFile) [][]api.UploadFile {
	if len(files) == 0 {
		return nil
	}
	batches := make([][]api.UploadFile, 0, (len(files)+uploadBatchSize-1)/uploadBatchSize)
	for len(files) > 0 {
		size := uploadBatchSize
		if len(files) < size {
			size = len(files)
		}
		batches = append(batches, files[:size])
		files = files[size:]
	}
	return batches
}

// printImportUploadDryRun reports what an upload would send, without sending it.
func printImportUploadDryRun(printer *output.Printer, files []api.UploadFile) error {
	printer.Step("Dry run: %s would be uploaded", output.CountLabel(len(files), "file"))
	for _, file := range files {
		printer.Info("%s", file.Path)
	}
	printer.Info("entries DroppedNeedle cannot identify would be left for review in its web UI")
	printer.Success("Dry run complete — nothing was uploaded")
	return nil
}

// collectUploadFiles expands the given paths into the files to upload. Regular
// files are taken as they are, directories are walked recursively.
func collectUploadFiles(paths []string) ([]api.UploadFile, error) {
	var files []api.UploadFile

	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("cannot read upload path: %w", err)
		}

		if !info.IsDir() {
			if isUploadableFile(path) {
				files = append(files, api.UploadFile{Name: filepath.Base(path), Path: path})
			}
			continue
		}

		walkErr := filepath.WalkDir(path, func(entry string, dirEntry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if strings.HasPrefix(dirEntry.Name(), ".") && entry != path {
				if dirEntry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if dirEntry.IsDir() || !dirEntry.Type().IsRegular() {
				return nil
			}
			if !isUploadableFile(entry) {
				return nil
			}
			files = append(files, api.UploadFile{Name: dirEntry.Name(), Path: entry})
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("cannot walk %s: %w", path, walkErr)
		}
	}

	if len(files) == 0 {
		return nil, errors.New("no files to upload")
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// isUploadableFile reports whether DroppedNeedle's drop import accepts the
// file name: an audio container it can read, or a .zip archive it can unpack.
// Everything else (cover art, logs, cue sheets, playlists) is skipped locally
// because the server rejects a request containing any unsupported file.
func isUploadableFile(name string) bool {
	switch strings.ToLower(strings.TrimPrefix(filepath.Ext(name), ".")) {
	case "flac", "mp3", "ogg", "oga", "opus",
		"m4a", "m4b", "mp4", "aac", "wav", "wave",
		"zip":
		return true
	default:
		return false
	}
}

// waitForImportJob polls the job until every item settled or the timeout passes.
// Running out of time is not an error: the upload is already queued server side.
func waitForImportJob(ctx context.Context, printer *output.Printer, client *api.Client, jobID string, timeout time.Duration) (*api.ImportJob, error) {
	deadline := time.Now().Add(timeout)

	for {
		job, err := client.GetImportJob(ctx, jobID)
		if err != nil {
			return nil, err
		}
		if job.Settled() {
			return job, nil
		}
		if time.Now().After(deadline) {
			printer.Warn("identification is still running; check it later with 'needlectl import list'")
			return job, nil
		}
		printer.Debug("job %s: %s", importJobLabel(job.ID), settledLabel(job.Items))

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// needsReviewItems counts the entries that still wait for a decision.
func needsReviewItems(items []api.ImportItem) int {
	count := 0
	for _, item := range items {
		if item.NeedsReview() {
			count++
		}
	}
	return count
}

// settledLabel counts how many items already reached a final state.
func settledLabel(items []api.ImportItem) string {
	settled := 0
	for _, item := range items {
		if item.Settled() {
			settled++
		}
	}
	return fmt.Sprintf("%d of %d settled", settled, len(items))
}
