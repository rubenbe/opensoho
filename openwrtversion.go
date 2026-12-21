package main

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

var openwrtVersionRegexp = regexp.MustCompile(`(?i)(?:^|\s)(?:(\d+)\.(\d+)(?:\.(\d+))?(?:-(?:rc(\d+)|(SNAPSHOT)))?|SNAPSHOT)(?:\s|$)`)

// openwrtVersion returns the version in a device's os field, e.g. "25.12.5"
// for "OpenWrt 25.12.5 r33051-f5dae5ece4", or "" when there is none. Release
// candidates and snapshots are versions of their own.
func openwrtVersion(os string) string {
	return strings.TrimSpace(openwrtVersionRegexp.FindString(os))
}

// openwrtVersionSortKey returns a key which orders versions from old to new:
// no version, releases (each after its release candidates), SNAPSHOT.
func openwrtVersionSortKey(version string) []int {
	m := openwrtVersionRegexp.FindStringSubmatch(version)
	if m == nil {
		return []int{-1}
	}
	if m[1] == "" { // the main branch snapshot
		return []int{math.MaxInt}
	}
	number := func(s string, missing int) int {
		if s == "" {
			return missing
		}
		n, _ := strconv.Atoi(s) // digits only, out of range gives the maximum
		return n
	}
	missingPatch := 0
	if m[5] != "" { // a branch snapshot (24.10-SNAPSHOT) is ahead of its releases
		missingPatch = math.MaxInt
	}
	return []int{number(m[1], 0), number(m[2], 0), number(m[3], missingPatch), number(m[4], math.MaxInt)}
}

type openwrtVersionCount struct {
	Version string   `json:"version"` // "" when unknown
	Count   int      `json:"count"`
	Os      []string `json:"os"` // the distinct os values with this version
}

// countOpenwrtVersions counts the os values per OpenWrt version, newest
// version first and unknown last.
func countOpenwrtVersions(osValues []string) []openwrtVersionCount {
	byVersion := map[string]*openwrtVersionCount{}
	for _, os := range osValues {
		version := openwrtVersion(os)
		entry := byVersion[version]
		if entry == nil {
			entry = &openwrtVersionCount{Version: version}
			byVersion[version] = entry
		}
		entry.Count++
		if !slices.Contains(entry.Os, os) {
			entry.Os = append(entry.Os, os)
		}
	}

	versions := make([]openwrtVersionCount, 0, len(byVersion))
	for _, entry := range byVersion {
		slices.Sort(entry.Os)
		versions = append(versions, *entry)
	}
	slices.SortFunc(versions, func(a, b openwrtVersionCount) int {
		return cmp.Or(
			slices.Compare(openwrtVersionSortKey(b.Version), openwrtVersionSortKey(a.Version)),
			cmp.Compare(a.Version, b.Version),
		)
	})
	return versions
}

// apiOpenwrtVersions counts the devices per OpenWrt version, for the
// dashboard's "OpenWrt Versions" chart.
func apiOpenwrtVersions(e *core.RequestEvent) error {
	devices, err := e.App.FindAllRecords("devices")
	if err != nil {
		return e.InternalServerError("Failed to load devices", err)
	}

	osValues := make([]string, 0, len(devices))
	for _, d := range devices {
		osValues = append(osValues, d.GetString("os"))
	}

	return e.JSON(200, map[string]any{"versions": countOpenwrtVersions(osValues)})
}
