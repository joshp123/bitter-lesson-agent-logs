package main

import (
	"strings"

	"github.com/rs/zerolog"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/logging"
)

const maskedSecretText = "[secret]"

// secretMasker replaces what gitleaks' maintained rules find with [secret].
// One per worker: a gitleaks detector is not documented as safe to share.
type secretMasker struct {
	detector *detect.Detector
}

func newSecretMasker() (*secretMasker, error) {
	logging.Logger = zerolog.Nop()
	detector, err := detect.NewDetectorDefaultConfig()
	if err != nil {
		return nil, err
	}
	return &secretMasker{detector: detector}, nil
}

// maskSecrets scans text, replaces every finding and scans again until
// gitleaks finds nothing: some matches only appear once an earlier one is
// replaced. A finding gitleaks decoded (for example from base64) is not in the
// text verbatim, so its whole lines are replaced.
func (masker *secretMasker) maskSecrets(text string) string {
	for pass := 0; pass < 5; pass++ {
		findings := masker.detector.DetectString(text)
		if len(findings) == 0 {
			return text
		}
		for _, finding := range findings {
			switch {
			case finding.Secret != "" && strings.Contains(text, finding.Secret):
				text = strings.ReplaceAll(text, finding.Secret, maskedSecretText)
			case finding.Match != "" && strings.Contains(text, finding.Match):
				text = strings.ReplaceAll(text, finding.Match, maskedSecretText)
			default:
				text = replaceLinesWithMaskedSecret(text, finding.StartLine, finding.EndLine)
			}
		}
	}
	for _, finding := range masker.detector.DetectString(text) {
		text = replaceLinesWithMaskedSecret(text, finding.StartLine, finding.EndLine)
	}
	if len(masker.detector.DetectString(text)) > 0 {
		return maskedSecretText
	}
	return text
}

// replaceLinesWithMaskedSecret replaces lines first to last (counted from 0,
// as gitleaks reports them for a string) with [secret].
func replaceLinesWithMaskedSecret(text string, first, last int) string {
	lines := strings.Split(text, "\n")
	if first < 0 {
		first = 0
	}
	if last >= len(lines) {
		last = len(lines) - 1
	}
	for index := first; index <= last; index++ {
		lines[index] = maskedSecretText
	}
	return strings.Join(lines, "\n")
}
