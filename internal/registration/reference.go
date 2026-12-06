// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"regexp"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Attribution keys carried into Cvent's referenceId besides every utm_* key:
// ref and common ad click IDs, as in linuxfoundation/lfx-self-serve#6565.
var attributionKeys = []string{
	"ref", "gclid", "fbclid", "msclkid", "dclid", "twclid", "li_fat_id", "ttclid", "wbraid", "gbraid",
}

const (
	attributionUTMPrefix   = "utm_"
	maxAttributionValueLen = 60
	// emptyReferenceID marks an LFX registration that carried no attribution.
	emptyReferenceID = "lfx"
)

var (
	attributionKeyShape = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)
	// Anything outside this set is dropped, so a value can never carry a
	// quote into a Cvent filter or a separator into the referenceId.
	attributionValueDrop = regexp.MustCompile(`[^A-Za-z0-9._~-]`)
)

// ReferenceID compacts allow-listed attribution into Cvent's referenceId as
// key=value pairs sorted by key and joined with "|", the separator proven on
// the test event. Pairs that would exceed Cvent's limit are left out. It is
// "lfx" when nothing is kept.
func ReferenceID(attribution map[string]string) string {
	keys := make([]string, 0, len(attribution))
	for key := range attribution {
		if strings.HasPrefix(key, attributionUTMPrefix) || slices.Contains(attributionKeys, key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	var pairs []string
	length := 0
	for _, key := range keys {
		if !attributionKeyShape.MatchString(key) {
			continue
		}
		value := attributionValueDrop.ReplaceAllString(attribution[key], "")
		value = value[:min(len(value), maxAttributionValueLen)]
		if value == "" {
			continue
		}
		pair := key + "=" + value
		next := length + len(pair)
		if len(pairs) > 0 {
			next++
		}
		if next > cvent.MaxReferenceIDLength {
			continue
		}
		pairs = append(pairs, pair)
		length = next
	}
	if len(pairs) == 0 {
		return emptyReferenceID
	}
	return strings.Join(pairs, "|")
}
