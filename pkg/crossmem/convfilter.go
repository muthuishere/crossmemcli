package crossmem

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Conversation export formats, for ConvExportOptions.Format.
const (
	// ExportFormatQA writes qa.jsonl: one QARecord per line. The default, and
	// the only format import reads back.
	ExportFormatQA = "qa"
	// ExportFormatChat writes train.jsonl: one ChatRecord per line, for
	// fine-tuning. Pairs without a question or without an answer are skipped.
	ExportFormatChat = "chat"
)

const exportDateLayout = "2006-01-02"

// ChatRecord is one training pair: a user message and the assistant's answer.
type ChatRecord struct {
	Messages []Message `json:"messages"`
}

// ConvExportDropped counts the pairs an export left out. A pair is counted
// once, under the first filter that dropped it, in field order.
type ConvExportDropped struct {
	Empty    int `json:"empty"`
	Since    int `json:"since"`
	Until    int `json:"until"`
	Exclude  int `json:"exclude"`
	MinChars int `json:"minChars"`
}

// add records one dropped pair under reason.
func (d *ConvExportDropped) add(reason dropReason) {
	switch reason {
	case dropEmpty:
		d.Empty++
	case dropSince:
		d.Since++
	case dropUntil:
		d.Until++
	case dropExclude:
		d.Exclude++
	case dropMinChars:
		d.MinChars++
	}
}

type dropReason int

const (
	keepPair dropReason = iota
	dropEmpty
	dropSince
	dropUntil
	dropExclude
	dropMinChars
)

// convFilter decides which pairs an export keeps. It is read-only once built,
// so export workers share one.
type convFilter struct {
	chat     bool
	since    string
	until    string
	exclude  []*regexp.Regexp
	minChars int
	replace  []replaceRule
}

func newConvFilter(opts ConvExportOptions) (convFilter, error) {
	f := convFilter{until: opts.Until, minChars: opts.MinChars}
	if opts.Since != "" {
		at, day, err := parseSince(opts.Since, time.Now())
		if err != nil {
			return f, err
		}
		// Pair times are RFC 3339 in UTC, so both forms compare as strings.
		f.since = at.UTC().Format(time.RFC3339)
		if day {
			f.since = opts.Since
		}
	}
	switch opts.Format {
	case "", ExportFormatQA:
	case ExportFormatChat:
		f.chat = true
	default:
		return f, fmt.Errorf("unknown export format %q (want %s or %s)", opts.Format, ExportFormatQA, ExportFormatChat)
	}
	for _, d := range []struct{ name, value string }{{"until", opts.Until}} {
		if d.value == "" {
			continue
		}
		if _, err := time.Parse(exportDateLayout, d.value); err != nil {
			return f, fmt.Errorf("invalid %s date %q (want YYYY-MM-DD)", d.name, d.value)
		}
	}
	if f.since != "" && f.until != "" && f.since[:len(exportDateLayout)] > f.until {
		return f, fmt.Errorf("since date %s is after until date %s", f.since, f.until)
	}
	if f.minChars < 0 {
		return f, fmt.Errorf("min chars must not be negative, got %d", f.minChars)
	}
	for _, pattern := range opts.Exclude {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return f, fmt.Errorf("invalid exclude pattern %q: %w", pattern, err)
		}
		f.exclude = append(f.exclude, re)
	}
	for _, text := range opts.Replace {
		rule, err := parseReplaceRule(text)
		if err != nil {
			return f, err
		}
		f.replace = append(f.replace, rule)
	}
	return f, nil
}

// active reports whether the filter can drop anything.
func (f convFilter) active() bool {
	return f.chat || f.since != "" || f.until != "" || len(f.exclude) > 0 || f.minChars > 0
}

func (f convFilter) check(pair QARecord) dropReason {
	q, a := strings.TrimSpace(pair.Q), strings.TrimSpace(pair.A)
	if f.chat && (q == "" || a == "") {
		return dropEmpty
	}
	// Time is RFC 3339 in UTC, so its date prefix compares as a string.
	day := pair.Time
	if len(day) > len(exportDateLayout) {
		day = day[:len(exportDateLayout)]
	}
	if f.since != "" && (len(f.since) > len(exportDateLayout) && pair.Time < f.since || day < f.since[:len(exportDateLayout)]) {
		return dropSince
	}
	if f.until != "" && day > f.until {
		return dropUntil
	}
	for _, re := range f.exclude {
		if re.MatchString(pair.Q) || re.MatchString(pair.A) {
			return dropExclude
		}
	}
	if utf8.RuneCountInString(a) < f.minChars {
		return dropMinChars
	}
	return keepPair
}

// record is the value written for a kept pair.
func (f convFilter) record(pair QARecord) any {
	if !f.chat {
		return pair
	}
	return ChatRecord{Messages: []Message{
		{Role: "user", Content: pair.Q},
		{Role: "assistant", Content: pair.A},
	}}
}

func (f convFilter) fileName() string {
	if f.chat {
		return chatJSONLName
	}
	return qaJSONLName
}
