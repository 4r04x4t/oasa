package observer

import (
	"regexp"
	"sort"
	"strings"
)

// Group is one channel of a server with its bitrate and format variants
// side by side (multi-channel sites like radiorecord.ru, multi-bitrate
// pages like europa2.sk).
type Group struct {
	Channel  string  `json:"channel"`
	Variants []Mount `json:"variants"`
}

var (
	variantToken = regexp.MustCompile(`(?i)\b(\d{2,3}\s*(k|kb|kbps|kbit|kbit/s)?|mp3|aac\+?|aacp|he-?aac|ogg|opus|flac|vorbis|hi|high|lo|low|mid|hq|lq|sd|hd|mobile|stereo|mono)\b`)
	nonWord      = regexp.MustCompile(`[^\p{L}\p{N}]+`)
)

// channelKey reduces a mount to its channel: the name (or the mount path)
// without bitrate and format words.
func channelKey(m Mount) (string, string) {
	label := strings.TrimSpace(m.Name)
	if label == "" || strings.EqualFold(label, "unspecified name") {
		label = strings.Trim(m.Mount, "/;")
		if i := strings.LastIndex(label, "."); i > 0 {
			label = label[:i]
		}
	}
	key := variantToken.ReplaceAllString(strings.ReplaceAll(strings.ReplaceAll(label, "_", " "), "-", " "), " ")
	key = strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(key), " "))
	if key == "" {
		key = strings.ToLower(label)
	}
	display := strings.TrimSpace(variantToken.ReplaceAllString(label, ""))
	display = strings.Trim(strings.Join(strings.Fields(display), " "), " -_|,()[]")
	if display == "" {
		display = label
	}
	return key, display
}

// GroupMounts groups mounts by channel name. Groups keep the order of their
// first mount by name; variants are sorted by bitrate, highest first.
func GroupMounts(mounts []Mount) []Group {
	index := map[string]int{}
	var groups []Group
	for _, m := range mounts {
		key, display := channelKey(m)
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, Group{Channel: display})
		}
		groups[i].Variants = append(groups[i].Variants, m)
	}
	for i := range groups {
		sort.SliceStable(groups[i].Variants, func(a, b int) bool {
			return groups[i].Variants[a].Bitrate > groups[i].Variants[b].Bitrate
		})
	}
	sort.SliceStable(groups, func(a, b int) bool { return strings.ToLower(groups[a].Channel) < strings.ToLower(groups[b].Channel) })
	if groups == nil {
		groups = []Group{}
	}
	return groups
}
