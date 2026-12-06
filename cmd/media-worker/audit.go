package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/internal/media"
)

type auditOptions struct {
	format string
}

func parseAudit(args []string) (*auditOptions, error) {
	if len(args) == 0 {
		return nil, nil
	}
	if args[0] != "audit" {
		return nil, fmt.Errorf("usage: media-worker [audit [-format json|csv]]")
	}
	var options auditOptions
	flags := flag.NewFlagSet("media-worker audit", flag.ContinueOnError)
	flags.StringVar(&options.format, "format", "json", "report format (json or csv)")
	if err := flags.Parse(args[1:]); err != nil {
		return nil, err
	}
	if flags.NArg() != 0 || (options.format != "json" && options.format != "csv") {
		return nil, fmt.Errorf("usage: media-worker audit [-format json|csv]")
	}
	return &options, nil
}

func (o auditOptions) run(ctx context.Context, store *media.Store, storage media.MinIO) error {
	report, err := store.Audit(ctx, storage)
	if err != nil {
		return err
	}
	if o.format == "json" {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}
	if err := writeAuditCSV(os.Stdout, report.Findings); err != nil {
		return err
	}
	s := report.Summary
	fmt.Fprintf(os.Stderr,
		"bucket %s: %d registered keys, %d scanned objects, %d missing videos, %d missing images, %d unregistered objects, %d changing, %d deletion failures, %d outside the catalog layout\n",
		report.Bucket, s.RegisteredKeys, s.ScannedObjects, s.MissingVideos, s.MissingImages, s.Unregistered,
		s.Changing, s.DeletionFailed, s.Unmanaged,
	)
	return nil
}

func writeAuditCSV(w io.Writer, findings []media.Finding) error {
	output := csv.NewWriter(w)
	if err := output.Write([]string{"difference", "activity", "kind", "resource_id", "media", "key"}); err != nil {
		return err
	}
	for _, row := range findings {
		if err := output.Write([]string{
			row.Difference, row.Activity, row.Kind, csvText(row.ID), row.Media, csvText(row.Key),
		}); err != nil {
			return err
		}
	}
	output.Flush()
	return output.Error()
}

func csvText(value string) string {
	// Keep IDs and keys from being interpreted as formulas by spreadsheets.
	first, _ := utf8.DecodeRuneInString(strings.TrimSpace(value))
	if strings.ContainsRune("=+-@＝＋－＠", first) {
		return "'" + value
	}
	return value
}
