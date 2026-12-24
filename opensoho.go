package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/endobit/oui"
	"github.com/google/uuid"
	//"ganigeorgiev.com/pocketbase/pocketbase/plugins/ghupdate"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/migratecmd"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/filesystem"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/security"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/reugn/wifiqr"
	"github.com/rubenbe/opensoho/frequencyplan"
	"github.com/rubenbe/opensoho/htmodes"
	"github.com/rubenbe/opensoho/integrations/opnsense"
	"github.com/rubenbe/opensoho/lldp"
	"github.com/rubenbe/opensoho/mqtt"
	"github.com/rubenbe/opensoho/poe"
	"github.com/rubenbe/opensoho/records"
	"github.com/rubenbe/opensoho/ui"
)

// Files that need to be extracted at startup
//
//go:embed pb_migrations/**
var embeddedFiles embed.FS

// The actual radio-dump logic, pushed to /usr/share/opensoho/dump-radios.uc.
// Not deployed at the hotplug.d entry point itself - see
// dumpRadiosHotplugShim below for why.
//
//go:embed scripts/dump-radios.uc
var dumpRadiosScript string

// Companion to dumpRadiosScript, pushed to /usr/share/opensoho/dump-radios-caps.uc.
// Split out because it imports nl80211/digest, which aren't installed on
// wifi-less hardware - see dump-radios.uc's header.
//
//go:embed scripts/dump-radios-caps.uc
var dumpRadiosCapsScript string

// The actual hotplug script pushed to /etc/hotplug.d/openwisp/opensoho.
// /sbin/hotplug-call sources scripts there with shell `.` (dot-sourcing),
// not exec - it ignores the shebang and parses the file as shell syntax
// directly, so a ucode file can't be deployed at this path itself. This
// shim is real shell that hands off to dumpRadiosScript as a child process.
//
//go:embed scripts/dump-radios-hotplug.sh
var dumpRadiosHotplugShim string

// Hotplug script pushed to the router at /etc/hotplug.d/openwisp/opensoho-poe
//
//go:embed scripts/dump-poe.sh
var dumpPoeScript string

func copyEmbedDirToDisk(embedFS fs.FS, targetDir string) error {
	return fs.WalkDir(embedFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		targetPath := filepath.Join(targetDir, path)

		if d.IsDir() {
			return os.MkdirAll(targetPath, os.ModePerm)
		}

		// Ensure parent directory exists
		if err := os.MkdirAll(filepath.Dir(targetPath), os.ModePerm); err != nil {
			return err
		}

		// Open embedded file
		srcFile, err := embedFS.Open(path)
		if err != nil {
			return err
		}
		defer srcFile.Close()

		// Create or overwrite file on disk
		dstFile, err := os.Create(targetPath)
		if err != nil {
			return err
		}
		defer dstFile.Close()

		_, err = io.Copy(dstFile, srcFile)
		return err
	})
}

// radioInterfaceRegexp matches the netdev names netifd derives from a wifi
// device, e.g. "phy0-ap0", "wl1-ap2" and - on drivers that expose several
// radios on a single wiphy, like MediaTek MT7996 - "phy0.2-ap0".
var radioInterfaceRegexp = regexp.MustCompile(`^(?:phy|wl)(\d+)(?:\.(\d+))?-`)

// vlanInterfaceRegexp matches the VLAN interfaces OpenWRT builds on a wireless
// one, "<ifname>-<vlan id>" (e.g. "phy0.1-ap0-130"). The "vl" form is what we
// emitted before, still matched for devices yet to take the new config. The AP
// ends in "-ap0" and matches neither.
var vlanInterfaceRegexp = regexp.MustCompile(`-(?:vl)?\d+$`)

// isVlanInterface reports whether a name is one of our own VLAN interfaces.
func isVlanInterface(name string) bool {
	return vlanInterfaceRegexp.MatchString(name)
}

var requiredReferenceRegexp = regexp.MustCompile(`part of a required reference in record \w+ \((\w+) collection\)`)

// replace the generic PocketBase error, returned when a
// device is still referenced, by a more user friendly one naming the collection.
// Other errors are returned unchanged.
func deviceDeleteError(name string, err error) error {
	var apiErr *router.ApiError
	if !errors.As(err, &apiErr) {
		return err
	}
	reason, ok := apiErr.RawData().(error)
	if !ok {
		return err
	}
	m := requiredReferenceRegexp.FindStringSubmatch(reason.Error())
	if m == nil {
		return err
	}
	return router.NewBadRequestError(fmt.Sprintf("Cannot delete device %q because it is still used in the %q collection.", name, m[1]), nil)
}

// extractRadioNumber derives the radio index from a wireless interface name.
//
// For the classic one-wiphy-per-radio naming the phy index is the radio index
// ("phy1-ap0" -> 1). Multi-radio wiphys append the radio index to the phy
// index ("phy0.2-ap0" -> 2), which only lines up with the UCI wifi-device
// numbering as long as there is a single wiphy: with a second wiphy in play
// ("phy1.2-ap0") the radios of phy0 come first, and how many there are cannot
// be told from the interface name, so those are reported as an error rather
// than guessed at.
func extractRadioNumber(s string) (int, error) {
	match := radioInterfaceRegexp.FindStringSubmatch(s)
	if len(match) < 3 {
		return 0, fmt.Errorf("radio number not found in string: %s", s)
	}
	if match[2] == "" {
		return strconv.Atoi(match[1])
	}
	if match[1] != "0" {
		return 0, fmt.Errorf("radio number is ambiguous in string: %s", s)
	}
	return strconv.Atoi(match[2])
}

// parseRadioName extracts the radio index from an OpenSoho dump radio name
// (the UCI wifi-device section name, e.g. "radio0" -> 0).
func parseRadioName(name string) (int, error) {
	return strconv.Atoi(strings.TrimPrefix(name, "radio"))
}

func uciBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "on", "true", "yes", "enabled":
		return true
	}
	return false
}

func updateDeviceHealth(app core.App, currenttime types.DateTime) {
	oldesttime := currenttime.Add(-60 * time.Second)

	// Collect the devices that are about to transition to unhealthy so we can
	// flip their Home Assistant availability to offline.
	var transitioning []struct {
		Id string `db:"id"`
	}
	err := app.DB().
		NewQuery("select id from devices where health_status != \"unhealthy\" and last_seen <= {:offset}").
		Bind(dbx.Params{"offset": oldesttime.String()}).All(&transitioning)
	if err != nil {
		fmt.Println("Failed to query transitioning devices")
		fmt.Println(err)
	}

	_, err = app.DB().
		NewQuery("update devices set health_status = \"unhealthy\" where last_seen <= {:offset}").
		Bind(dbx.Params{"offset": oldesttime.String()}).Execute()
	if err != nil {
		fmt.Println("Failed to update device health")
		fmt.Println(err)
		return
	}

	for _, d := range transitioning {
		mqtt.PublishDeviceOffline(d.Id)
	}
}
func updateLastSeen(e *core.RequestEvent, record *core.Record) error {
	record.Set("last_seen", time.Now())
	record.Set("health_status", "healthy")
	record.Set("ip_address", e.RealIP())
	return e.App.Save(record)
}

func frequencyToBand(frequency int) string {
	return frequencyplan.FrequencyToBand(frequency)
}

// frequencyToUciBand maps a frequency to the value UCI expects for the
// wifi-device "band" option (e.g. 2412 -> "2g"). Returns "" for unknown bands.
func frequencyToUciBand(frequency int) string {
	return bandToUciBand(frequencyToBand(frequency))
}

// bandToUciBand maps the band vocabulary frequencyplan/htmodes use to the value
// UCI expects for the wifi-device "band" option (e.g. "5" -> "5g"). Returns ""
// for unknown bands.
func bandToUciBand(band string) string {
	switch band {
	case "2.4":
		return "2g"
	case "5":
		return "5g"
	case "6":
		return "6g"
	case "60":
		return "60g"
	default:
		return ""
	}
}

// uciBandToBand is the inverse of frequencyToUciBand, mapping the UCI
// wifi-device "band" option to the band vocabulary frequencyplan/htmodes use
// (e.g. "5g" -> "5"). Returns "" for unknown bands.
func uciBandToBand(uciband string) string {
	switch uciband {
	case "2g":
		return "2.4"
	case "5g":
		return "5"
	case "6g":
		return "6"
	case "60g":
		return "60"
	default:
		return ""
	}
}

func isRandomizedMAC(mac string) bool {
	parts := strings.SplitN(mac, ":", 2)
	if len(parts) == 0 {
		return false
	}
	b, err := strconv.ParseUint(parts[0], 16, 8)
	if err != nil {
		return false
	}
	return b&0x02 != 0
}

func lookupVendor(mac string) string {
	if isRandomizedMAC(mac) {
		return "randomized"
	}
	return oui.Vendor(mac)
}

func maxInt(a int, b int) int {
	if a > b {
		return a
	} else {
		return b
	}
}

func frequencyToChannel(freqMHz int) (int, bool) {
	return frequencyplan.FrequencyToChannel(freqMHz)
}

func htModesForBand(band string) ([]string, bool) {
	validHtModes := map[string][]string{
		"2.4": {"HT20", "HT40", "HE20", "HE40", "EHT20", "EHT40"},
		"5":   {"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160", "HE20", "HE40", "HE80", "HE160", "EHT20", "EHT40", "EHT80", "EHT160"},
		"6":   {"HE20", "HE40", "HE80", "HE160", "EHT20", "EHT40", "EHT80", "EHT160", "EHT320"},
	}

	htmodes, ok := validHtModes[band]
	return htmodes, ok
}

// wifiGenerations is the single source of truth mapping an htmode prefix to
// its WiFi generation, ordered so the longer EHT/VHT prefixes are checked
// before the HE/HT prefixes they'd otherwise be mistaken for.
var wifiGenerations = []struct {
	prefix string
	label  string
	gen    int
}{
	{"EHT", "Wifi 7", 7},
	{"VHT", "Wifi 5", 5},
	{"HE", "Wifi 6", 6},
	{"HT", "Wifi 4", 4},
}

func htModeToWifiGeneration(htmode string) (string, int) {
	for _, g := range wifiGenerations {
		if strings.HasPrefix(htmode, g.prefix) {
			return g.label, g.gen
		}
	}
	return "", 0
}

// htModeGenerationPrefix returns just the matched prefix (e.g. "HE"), or ""
// when htmode is empty/unset ("auto") or unrecognized.
func htModeGenerationPrefix(htmode string) string {
	for _, g := range wifiGenerations {
		if strings.HasPrefix(htmode, g.prefix) {
			return g.prefix
		}
	}
	return ""
}

func highestHtMode(modes []string) string {
	best := ""
	bestGen, bestWidth := 0, 0
	for _, m := range modes {
		_, gen := htModeToWifiGeneration(m)
		if gen == 0 {
			continue
		}
		width, ok := frequencyplan.HtmodeWidth(m)
		if !ok {
			continue
		}
		if gen > bestGen || (gen == bestGen && width > bestWidth) {
			best, bestGen, bestWidth = m, gen, width
		}
	}
	return best
}

// advertisedHtModes returns the modes the device reported for this radio, or
// nil when it reported none - unlike supportedHtModes, which substitutes the
// band's full list.
func advertisedHtModes(app core.App, device string, radio int) []string {
	rows, err := app.FindAllRecords("radio_ht_modes",
		dbx.HashExp{"device": device, "radio": radio})
	if err != nil || len(rows) == 0 {
		return nil
	}
	// The collection is unique on (device, radio), so there is at most one row.
	return rows[0].GetStringSlice("ht_modes")
}

// defaultHtModeWidth is the widest channel OpenSoho picks on its own, matching
// what OpenWrt's `wifi config` settles on. Wider stays an explicit choice.
func defaultHtModeWidth(band string) int {
	if band == "2.4" {
		return 20
	}
	return 80
}

// defaultHtMode returns the htmode for a radio that has none: the highest
// generation it advertises, capped at defaultHtModeWidth. Empty when the band
// is unknown or nothing was reported - guessing would hand EHT to hardware
// that can't do it.
func defaultHtMode(app core.App, device string, radio int, band string) string {
	bandModes, ok := htModesForBand(band)
	if !ok {
		return ""
	}
	advertised := advertisedHtModes(app, device, radio)
	if len(advertised) == 0 {
		return ""
	}

	maxWidth := defaultHtModeWidth(band)
	modes := make([]string, 0, len(bandModes))
	for _, m := range bandModes {
		if !slices.Contains(advertised, m) {
			continue
		}
		if width, ok := frequencyplan.HtmodeWidth(m); !ok || width > maxWidth {
			continue
		}
		modes = append(modes, m)
	}
	return highestHtMode(modes)
}

// Returns the list of modes, whether it is spported and/or an error
// If no rows are found, allow the config.
func supportedHtModes(app core.App, device string, radio int, band string) ([]string, bool, error) {
	bandModes, ok := htModesForBand(band)
	if !ok {
		return nil, false, nil
	}

	rows, err := app.FindAllRecords("radio_ht_modes",
		dbx.HashExp{"device": device, "radio": radio})
	if err != nil {
		return nil, true, err
	}
	// The collection is unique on (device, radio), so there is at most one row.
	var advertised []string
	if len(rows) > 0 {
		advertised = rows[0].GetStringSlice("ht_modes")
	}
	if len(advertised) == 0 {
		return bandModes, true, nil
	}

	modes := make([]string, 0, len(bandModes))
	for _, m := range bandModes {
		if slices.Contains(advertised, m) {
			modes = append(modes, m)
		}
	}
	return modes, true, nil
}

func validateRadioHtMode(app core.App, device string, radio int, frequency int, htmode string) error {
	// Empty HTMode is always allowed (auto)
	if htmode == "" {
		return nil
	}

	band := frequencyToBand(frequency)
	modes, ok, err := supportedHtModes(app, device, radio, band)
	if err != nil {
		return validation.NewError("validation_invalid_value", "Failed to look up supported HT modes")
	}
	if !ok {
		return validation.NewError("validation_invalid_value", "Invalid band")
	}
	if slices.Contains(modes, htmode) {
		return nil
	}
	if len(modes) == 0 {
		return validation.NewError("validation_invalid_value", fmt.Sprintf(
			"This radio does not support the %s GHz band", band))
	}

	highest := highestHtModeAllowedOnChannel(app, device, radio, frequency, modes)
	generation, _ := htModeToWifiGeneration(highest)
	return validation.NewError("validation_invalid_value", fmt.Sprintf(
		"%s is not supported by this radio. The highest supported mode is %s (%s)",
		htmode, highest, generation))
}

func highestHtModeAllowedOnChannel(app core.App, device string, radio int, frequency int, modes []string) string {
	usable := make([]string, 0, len(modes))
	for _, m := range modes {
		if validateRadioHtModeFlags(app, device, radio, frequency, m) == nil {
			usable = append(usable, m)
		}
	}
	if best := highestHtMode(usable); best != "" {
		return best
	}
	return highestHtMode(modes)
}

// validateRadioFrequency checks the user-set frequency against the frequencies
// the device actually advertised in the radio_frequencies collection. If the
// device hasn't reported a freqlist for this radio yet (no rows), validation is
// skipped so the radio can still be configured.
func validateRadioFrequency(app core.App, device string, radio int, frequency int) error {
	if frequency > 0 {
		if _, ok := frequencyplan.FrequencyToChannel(frequency); !ok {
			return validation.NewError("validation_invalid_value", "Frequency does not map to a known channel")
		}
	}

	freqs, err := app.FindAllRecords("radio_frequencies",
		dbx.HashExp{"device": device, "radio": radio})
	if err != nil {
		return validation.NewError("validation_invalid_value", "Failed to look up supported frequencies")
	}
	if len(freqs) == 0 {
		return nil
	}
	for _, f := range freqs {
		if f.GetInt("frequency") == frequency {
			return nil
		}
	}
	return validation.NewError("validation_invalid_value", "Frequency is not supported by this radio")
}

// advertisedBands returns the distinct bands the frequencies in
// radio_frequencies fall in, empty when the radio reported no freqlist yet.
func advertisedBands(app core.App, device string, radio int) ([]string, error) {
	rows, err := app.FindAllRecords("radio_frequencies",
		dbx.HashExp{"device": device, "radio": radio})
	if err != nil {
		return nil, err
	}
	frequencies := make([]int, 0, len(rows))
	for _, r := range rows {
		frequencies = append(frequencies, r.GetInt("frequency"))
	}
	return bandsForFrequencies(frequencies), nil
}

// validateRadioBand checks the user-set band against the bands the device
// actually advertised in the radio_frequencies collection. If the device hasn't
// reported a freqlist for this radio yet (no rows), validation is skipped so the
// radio can still be configured.
func validateRadioBand(app core.App, device string, radio int, band string) error {
	// Empty band is always allowed (auto)
	if band == "" {
		return nil
	}

	bands, err := advertisedBands(app, device, radio)
	if err != nil {
		return validation.NewError("validation_invalid_value", "Failed to look up supported frequencies")
	}
	if len(bands) == 0 {
		return nil
	}
	if slices.Contains(bands, band) {
		return nil
	}
	return validation.NewError("validation_invalid_value", fmt.Sprintf(
		"This radio does not support the %s GHz band; supported bands: %s GHz",
		band, strings.Join(bands, ", ")))
}

// validateRadioBandFrequency checks that an explicitly selected band agrees
// with the band the selected frequency falls in. Either half set to auto - an
// empty band, or auto_frequency (where the stored frequency is ignored and the
// config emits channel 'auto') - leaves the pair unconstrained.
func validateRadioBandFrequency(band string, autoFrequency bool, frequency int) error {
	if band == "" || autoFrequency || frequency <= 0 {
		return nil
	}
	frequencyBand := frequencyToBand(frequency)
	// An unmappable frequency is reported against the frequency field by
	// validateRadioFrequency; don't blame the band for it as well.
	if frequencyBand == "unknown" || frequencyBand == band {
		return nil
	}
	return validation.NewError("validation_invalid_value", fmt.Sprintf(
		"The %s GHz band does not match the selected frequency. Select an appropriate frequency or set to \"auto frequency\".",
		band))
}

// lookupTxPowerDbm returns the highest advertised dBm whose mW value equals mw,
// for the given device+radio. found is false when the device has no matching
// radio_tx_powers row (or none at all).
func lookupTxPowerDbm(app core.App, device string, radio int, mw int) (int, bool, error) {
	rows, err := app.FindAllRecords("radio_tx_powers",
		dbx.HashExp{"device": device, "radio": radio, "mw": mw})
	if err != nil {
		return 0, false, err
	}
	best, found := 0, false
	for _, r := range rows {
		if d := r.GetInt("dbm"); !found || d > best {
			best, found = d, true
		}
	}
	return best, found, nil
}

// nearestTxPower scans radio_tx_powers for device+radio and reports whether
// value exactly matches the field column ("mw" or "dbm"), plus the row whose
// field value is closest to it. closest is nil only when the radio has no rows.
// Distance is compared as the squared difference: tx power values are
// non-negative but v-value is not, and squaring avoids an abs helper while
// giving the same nearest result.
func nearestTxPower(app core.App, device string, radio int, field string, value int) (bool, *core.Record, error) {
	rows, err := app.FindAllRecords("radio_tx_powers",
		dbx.HashExp{"device": device, "radio": radio})
	if err != nil {
		return false, nil, err
	}
	exact := false
	var closest *core.Record
	bestDist := 0
	for _, r := range rows {
		v := r.GetInt(field)
		if v == value {
			exact = true
		}
		if dist := (v - value) * (v - value); closest == nil || dist < bestDist {
			closest, bestDist = r, dist
		}
	}
	return exact, closest, nil
}

// validateRadioTxPower checks a mW- or dBm-mode tx_power against the device's
// advertised radio_tx_powers table. Any value without a matching row is
// rejected, with a hint at the closest supported level (or a note that the
// radio has reported none). auto/empty modes need no lookup.
func validateRadioTxPower(app core.App, device string, radio int, mode string, txpower int) error {
	var field string
	switch mode {
	case "mW":
		field = "mw"
	case "dBm":
		field = "dbm"
	default: // auto / empty — no lookup
		return nil
	}

	exact, closest, err := nearestTxPower(app, device, radio, field, txpower)
	if err != nil {
		return validation.NewError("validation_invalid_value", "Failed to look up supported tx powers")
	}
	if exact {
		return nil
	}
	if closest == nil {
		return validation.NewError("validation_invalid_value", fmt.Sprintf(
			"%d %s is not a supported tx power; this radio has not reported any supported power levels yet",
			txpower, mode))
	}
	return validation.NewError("validation_invalid_value", fmt.Sprintf(
		"%d %s is not a supported tx power for this radio; closest supported value is %d mW (%d dBm)",
		txpower, mode, closest.GetInt("mw"), closest.GetInt("dbm")))
}

// validateRadioHtModeFlags rejects channel widths the device flagged as unusable on the configured channel.
// If the device hasn't a row for this frequency, validation is skipped  As such the radio can still be configured.
func validateRadioHtModeFlags(app core.App, device string, radio int, frequency int, htmode string) error {
	rows, err := app.FindAllRecords("radio_frequencies",
		dbx.HashExp{"device": device, "radio": radio, "frequency": frequency})
	if err != nil {
		return validation.NewError("validation_invalid_value", "Failed to look up supported frequencies")
	}
	if len(rows) == 0 {
		return nil
	}
	flags := rows[0].GetStringSlice("flags")

	switch {
	case strings.HasSuffix(htmode, "40"):
		if slices.Contains(flags, "no_ht40-") && slices.Contains(flags, "no_ht40+") {
			// A 40 MHz width needs an adjacent secondary channel, so it is not allowed when both no_ht40- and no_ht40+ are set
			return validation.NewError("validation_invalid_value", "40 MHz width not allowed on this channel")
		}
	case strings.HasSuffix(htmode, "320"):
		if slices.Contains(flags, "no_320mhz") {
			return validation.NewError("validation_invalid_value", "320 MHz width not allowed on this channel")
		}
	case strings.HasSuffix(htmode, "160"):
		if slices.Contains(flags, "no_160mhz") {
			return validation.NewError("validation_invalid_value", "160 MHz width not allowed on this channel")
		}
	case strings.HasSuffix(htmode, "80"):
		if slices.Contains(flags, "no_80mhz") {
			return validation.NewError("validation_invalid_value", "80 MHz width not allowed on this channel")
		}
	}
	return nil
}

func validateRadio(app core.App, record *core.Record) error {
	errs := validation.Errors{}
	frequency := record.GetInt("frequency")

	err := validateRadioFrequency(app, record.GetString("device"), record.GetInt("radio"), frequency)
	if err != nil {
		errs["frequency"] = err
	}

	htmode := record.GetString("htmode")

	err = validateRadioHtMode(app, record.GetString("device"), record.GetInt("radio"), frequency, htmode)
	if err != nil {
		errs["htmode"] = err
	} else if err = validateRadioHtModeFlags(app, record.GetString("device"), record.GetInt("radio"), frequency, htmode); err != nil {
		errs["htmode"] = err
	}

	if err := validateRadioTxPower(app, record.GetString("device"), record.GetInt("radio"),
		record.GetString("tx_power_mode"), record.GetInt("tx_power")); err != nil {
		errs["tx_power"] = err
	}
	band := record.GetString("band")
	if err := validateRadioBand(app, record.GetString("device"), record.GetInt("radio"),
		band); err != nil {
		errs["band"] = err
	} else if err := validateRadioBandFrequency(band,
		record.GetBool("auto_frequency"), frequency); err != nil {
		errs["band"] = err
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

type Client struct {
	MAC    string `json:"mac"`
	Assoc  bool   `json:"assoc"`
	Signal int    `json:"signal"`
	Bytes  struct {
		Rx uint64 `json:"rx"`
		Tx uint64 `json:"tx"`
	} `json:"bytes"`

	Rate struct {
		Rx uint64 `json:"rx"`
		Tx uint64 `json:"tx"`
	} `json:"rate"`
}

type Radio struct {
	Frequency int    `json:"frequency"`
	Channel   int    `json:"channel"`
	HTmode    string `json:"htmode"`
	TxPower   int    `json:"tx_power"`
	// Band is the wifi-device's UCI "band" option, empty when the dump
	// reported none. A switchable radio's freqlist spans several bands, so
	// only this says which one it is on.
	Band string `json:"band"`
	// Disabled mirrors the UCI wifi-device "disabled" option. Only the OpenSoho
	// dump knows about it; radios derived from the interface list are on air by
	// definition and leave it false.
	Disabled bool `json:"disabled"`
}

type Wireless struct {
	Clients   []Client `json:"clients"`
	SSID      string   `json:"ssid"`
	Frequency int      `json:"frequency"`
	Channel   int      `json:"channel"`
	HTmode    string   `json:"htmode"`
	TxPower   int      `json:"tx_power"`
}

type DHCPLease struct {
	MACAddress string `json:"mac"`
	ClientID   string `json:"client_id,omitempty"`
	Hostname   string `json:"client_name,omitempty"`
	IPAddress  string `json:"ip"`
	Expiry     int    `json:"expiry"`
}

type Statistics struct {
	RxFrameErrors     uint64 `json:"rx_frame_errors"`
	RxCrcErrors       uint64 `json:"rx_crc_errors"`
	TxHeartbeatErrors uint64 `json:"tx_heartbeat_errors"`
	RxOverErrors      uint64 `json:"rx_over_errors"`
	RxErrors          uint64 `json:"rx_errors"`
	TxPackets         uint64 `json:"tx_packets"`
	TxCarrierErrors   uint64 `json:"tx_carrier_errors"`
	RxPackets         uint64 `json:"rx_packets"`
	RxLengthErrors    uint64 `json:"rx_length_errors"`
	TxErrors          uint64 `json:"tx_errors"`
	TxAbortedErrors   uint64 `json:"tx_aborted_errors"`
	TxWindowErrors    uint64 `json:"tx_window_errors"`
	TxBytes           uint64 `json:"tx_bytes"`
	Collisions        uint64 `json:"collisions"`
	RxBytes           uint64 `json:"rx_bytes"`
	RxFifoErrors      uint64 `json:"rx_fifo_errors"`
	RxDropped         uint64 `json:"rx_dropped"`
	TxFifoErrors      uint64 `json:"tx_fifo_errors"`
	RxCompressed      uint64 `json:"rx_compressed"`
	Multicast         uint64 `json:"multicast"`
	TxCompressed      uint64 `json:"tx_compressed"`
	RxMissedErrors    uint64 `json:"rx_missed_errors"`
	TxDropped         uint64 `json:"tx_dropped"`
}

type Interface struct {
	MAC           string      `json:"mac"`
	Type          string      `json:"type"`
	Name          string      `json:"name"`
	Wireless      *Wireless   `json:"wireless,omitempty"`
	Statistics    *Statistics `json:"statistics,omitempty"`
	Speed         string      `json:"speed,omitempty"`
	BridgeMembers []string    `json:"bridge_members,omitempty"`
}

type Memory struct {
	Total     uint64 `json:"total"`
	Free      uint64 `json:"free"`
	Shared    uint64 `json:"shared"`
	Buffered  uint64 `json:"buffered"`
	Available uint64 `json:"available"`
	Cached    uint64 `json:"cached"`
}

type Swap struct {
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}

type Resources struct {
	Load   []float32 `json:"load"`
	Cpus   int       `json:"cpus"`
	Memory Memory    `json:"memory"`
	Swap   Swap      `json:"swap"`
}

type Neighbor struct {
	MAC       string `json:"mac"`
	State     string `json:"state"`
	Interface string `json:"Interface"`
	IP        string `json:"ip"`
}

type GeneralInfo struct {
	LocalTime int    `json:"local_time"`
	Uptime    int    `json:"uptime"`
	Hostname  string `json:"hostname"`
}

type MonitoringData struct {
	Type       string      `json:"type"`
	General    GeneralInfo `json:"general"`
	Interfaces []Interface `json:"interfaces"`
	Resources  Resources   `json:"resources"`
	DNSServers []string    `json:"dns_servers"`
	Neighbors  []Neighbor  `json:"neighbors"`
	DHCPLeases []DHCPLease `json:"dhcp_leases,omitempty"`
}

// OpenSoho monitoring payload, produced by scripts/dump-radios.uc.
// Shape: {"type":"OpenSoho","radios":[{"name":"radio0",...},...]} where each
// entry mirrors a UCI wifi-device augmented with iwinfo info / freqlist.

// IwinfoInfo holds the subset of `ubus call iwinfo info` we care about: the
// radio's runtime state. Everything else iwinfo reports there is wiphy-wide,
// so htmodes now comes from the per-band nl80211 caps instead.
type IwinfoInfo struct {
	Channel   int `json:"channel"`
	Frequency int `json:"frequency"`
	TxPower   int `json:"txpower"`
}

// IwinfoFreq is a single entry of `ubus call iwinfo freqlist`.
type IwinfoFreq struct {
	Channel    int      `json:"channel"`
	MHz        int      `json:"mhz"`
	Restricted bool     `json:"restricted"`
	Flags      []string `json:"flags"`
}

// IwinfoTxPower is a single entry of `ubus call iwinfo txpowerlist`.
type IwinfoTxPower struct {
	Dbm int `json:"dbm"`
	Mw  int `json:"mw"`
}

// RadioCaps holds a radio's nl80211 capability fields keyed by UCI band name:
// one entry for a section that names its band, every band the phy has when it
// doesn't. The empty key is a dump predating this shape, read against whatever
// band the section declares.
type RadioCaps map[string]*htmodes.Capabilities

const legacyCapsBand = ""

// UnmarshalJSON also accepts the single unkeyed blob older dumps send, so a
// device still running the previous script keeps parsing.
func (c *RadioCaps) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	byBand := map[string]*htmodes.Capabilities{}
	if err := json.Unmarshal(data, &byBand); err == nil {
		*c = byBand
		return nil
	}
	// Every legacy field is a number or an array, never an object, so the
	// decode above can only succeed on the band-keyed shape.
	var single htmodes.Capabilities
	if err := json.Unmarshal(data, &single); err != nil {
		return err
	}
	*c = RadioCaps{legacyCapsBand: &single}
	return nil
}

// IwinfoTxPowerList is the reply of `ubus call iwinfo txpowerlist`.
type IwinfoTxPowerList struct {
	Results []IwinfoTxPower `json:"results"`
}

// OpenSohoRadio is one wifi-device entry of the OpenSoho payload.
type OpenSohoRadio struct {
	Name       string     `json:"name"`
	Phy        string     `json:"phy"`
	Band       string     `json:"band"`
	RadioIndex string     `json:"radio_index"`
	Disabled   string     `json:"disabled"`
	Info       IwinfoInfo `json:"info"`
	Caps       RadioCaps  `json:"caps"`
	FreqList   struct {
		Results []IwinfoFreq `json:"results"`
	} `json:"freqlist"`
	// A pointer so an absent "txpowerlist" - which the dump omits rather than
	// report another radio's table - leaves the stored table alone, where an
	// empty one clears it.
	TxPowerList *IwinfoTxPowerList `json:"txpowerlist"`
}

// OpenSohoData is the decoded OpenSoho payload. The radios dump
// (scripts/dump-radios.uc) carries "radios"; the PoE dump
// (scripts/dump-poe.sh) carries "poe". Both share type "OpenSoho", so one
// struct decodes either: the absent key simply stays nil/empty.
type OpenSohoData struct {
	Type   string          `json:"type"`
	Radios []OpenSohoRadio `json:"radios"`
	Poe    *poe.Info       `json:"poe"`
	Lldp   *lldp.Info      `json:"lldp"`
}

func radiosFromOpenSoho(app core.App, device *core.Record, data OpenSohoData) map[int]Radio {
	// A PoE/LLDP dump shares the OpenSoho type but carries no "radios" key, so
	// it says nothing about the radios. Return nil (not an empty map) so
	// updateRadios leaves them alone: an empty non-nil map means "this device
	// has no wifi-devices" and disables every radio it already knows about.
	if data.Radios == nil {
		return nil
	}
	radios := make(map[int]Radio, len(data.Radios))
	for _, radio := range data.Radios {
		idx, err := parseRadioName(radio.Name)
		if err != nil {
			app.Logger().Error("Skipping radio with unparseable name",
				"device", device.GetString("id"), "radio", radio.Name, "error", err)
			continue
		}
		// Info holds the current operating values, which are 0 while the radio
		// is idle. HTmode is left empty on purpose: Info.HtModes lists the modes
		// the radio supports, not the one it is using.
		radios[idx] = Radio{
			Frequency: radio.Info.Frequency,
			Channel:   radio.Info.Channel,
			TxPower:   radio.Info.TxPower,
			Band:      uciBandToBand(radio.Band),
			Disabled:  uciBool(radio.Disabled),
		}
	}
	return radios
}

// radioBands returns the distinct Wi-Fi bands a radio supports, derived from
// its advertised frequency list. The result is sorted for deterministic output
// and excludes the "unknown" sentinel from frequencyToBand.
func radioBands(radio OpenSohoRadio) []string {
	frequencies := make([]int, 0, len(radio.FreqList.Results))
	for _, freq := range radio.FreqList.Results {
		frequencies = append(frequencies, freq.MHz)
	}
	return bandsForFrequencies(frequencies)
}

// bandsForFrequencies collapses frequencies into the distinct bands they fall
// in, sorted. Frequencies outside the known bands are dropped.
func bandsForFrequencies(frequencies []int) []string {
	seen := map[string]struct{}{}
	for _, mhz := range frequencies {
		band := frequencyToBand(mhz)
		if band == "unknown" {
			continue
		}
		seen[band] = struct{}{}
	}
	bands := make([]string, 0, len(seen))
	for band := range seen {
		bands = append(bands, band)
	}
	sort.Strings(bands)
	return bands
}

// radioHtModes returns the modes advertised for one radio, from the nl80211
// caps: the named band alone, or the union across every band the phy carries.
// iwinfo's own htmodes are never consulted - that list is the whole-wiphy
// union, wrong on shared-wiphy hardware (issue #59).
func radioHtModes(radio OpenSohoRadio) []string {
	if len(radio.Caps) == 0 {
		return nil
	}
	band := uciBandToBand(radio.Band)

	// A dump predating the band-keyed shape sends one blob; read it against
	// the band the section declares.
	if legacy, ok := radio.Caps[legacyCapsBand]; ok {
		if band == "" {
			return nil
		}
		return legacy.Modes(band)
	}

	if caps, ok := radio.Caps[radio.Band]; ok && band != "" {
		return caps.Modes(band)
	}

	seen := map[string]struct{}{}
	for uciband, caps := range radio.Caps {
		b := uciBandToBand(uciband)
		if b == "" {
			continue
		}
		for _, m := range caps.Modes(b) {
			seen[m] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	modes := make([]string, 0, len(seen))
	for m := range seen {
		modes = append(modes, m)
	}
	sort.Strings(modes)
	return modes
}

// handleOpenSohoMonitoring is the entry point for parsed OpenSoho radio dumps.
// It persists each radio's advertised frequency list into the
// radio_frequencies collection, keyed by (device, radio index).
func handleOpenSohoMonitoring(app core.App, device *core.Record, data OpenSohoData, current bool) {
	coll, err := app.FindCachedCollectionByNameOrId("radio_frequencies")
	if err != nil {
		app.Logger().Error("Failed to find radio_frequencies collection", "error", err)
		return
	}
	txColl, err := app.FindCachedCollectionByNameOrId("radio_tx_powers")
	if err != nil {
		app.Logger().Error("Failed to find radio_tx_powers collection", "error", err)
		return
	}
	htColl, err := app.FindCachedCollectionByNameOrId("radio_ht_modes")
	if err != nil {
		app.Logger().Error("Failed to find radio_ht_modes collection", "error", err)
		return
	}
	deviceProxy := records.NewDevice(device)

	for _, radio := range data.Radios {
		idx, err := parseRadioName(radio.Name)
		if err != nil {
			app.Logger().Error("Skipping radio with unparseable name",
				"device", device.GetString("id"), "radio", radio.Name, "error", err)
			continue
		}

		// An empty freqlist means the frequencies could not be seen, not that
		// the radio has none: an idle radio sits on the world regulatory
		// domain, which has no 6 GHz rules at all, so a 6 GHz radio reports
		// nothing until it comes up. Wiping the rows would destroy the only
		// evidence of which band the radio is on.
		if len(radio.FreqList.Results) > 0 {
			if err := syncRadioFrequencies(app, coll, device, idx, radio.FreqList.Results); err != nil {
				app.Logger().Error("Failed to sync radio frequencies",
					"device", device.GetString("id"), "radio", radio.Name, "error", err)
				continue
			}
		}

		if radio.TxPowerList != nil {
			if err := syncRadioTxPowers(app, txColl, device, idx, radio.TxPowerList.Results); err != nil {
				app.Logger().Error("Failed to sync radio tx powers",
					"device", device.GetString("id"), "radio", radio.Name, "error", err)
				continue
			}
		}

		if err := syncRadioHtModes(app, htColl, device, idx, radioHtModes(radio)); err != nil {
			app.Logger().Error("Failed to sync radio ht modes",
				"device", device.GetString("id"), "radio", radio.Name, "error", err)
			continue
		}
	}

	if deviceProxy.EnsureNumRadios(len(data.Radios)) {
		if err := app.Save(deviceProxy); err != nil {
			app.Logger().Error("Failed to update numradios",
				"device", device.GetString("id"), "error", err)
		}
	}

	if data.Poe != nil {
		if err := poe.Sync(app, device, *data.Poe); err != nil {
			app.Logger().Error("Failed to sync poe ports",
				"device", device.GetString("id"), "error", err)
		}
		if current {
			mqtt.PublishPoE(device, *data.Poe)
		}
	}

	if data.Lldp != nil {
		if err := lldp.Sync(app, device, *data.Lldp); err != nil {
			app.Logger().Error("Failed to sync lldp neighbors",
				"device", device.GetString("id"), "error", err)
		}
	}
}

// syncRadioFrequencies reconciles the radio_frequencies rows for a single
// (device, radio) with the supplied freqlist. Rows are matched by frequency and
// adjusted in place; only newly advertised frequencies are inserted and only
// dropped frequencies are deleted, so the stored set always reflects the latest
// dump without churning unchanged rows.
func syncRadioFrequencies(app core.App, coll *core.Collection, device *core.Record, idx int, freqs []IwinfoFreq) error {
	// The flags field is a select with a fixed set of accepted values; drop any
	// flag the schema doesn't know about so an unexpected one doesn't fail the
	// whole save.
	var allowedFlags []string
	if field, ok := coll.Fields.GetByName("flags").(*core.SelectField); ok {
		allowedFlags = field.Values
	}

	return app.RunInTransaction(func(txApp core.App) error {
		existing, err := txApp.FindAllRecords("radio_frequencies",
			dbx.HashExp{"device": device.Id, "radio": idx})
		if err != nil {
			return err
		}
		// Index the existing rows by frequency. Together with the (device, radio)
		// scope of the query above this is the (device, radio, frequency) key we
		// upsert against, so unchanged frequencies keep their row instead of being
		// deleted and re-created.
		byFreq := make(map[int]*core.Record, len(existing))
		for _, rec := range existing {
			byFreq[rec.GetInt("frequency")] = rec
		}

		for _, f := range freqs {
			rec, ok := byFreq[f.MHz]
			if ok {
				// Adjust the existing row in place and remove it from the map so it
				// isn't treated as stale below.
				delete(byFreq, f.MHz)
			} else {
				rec = core.NewRecord(coll)
				rec.Set("device", device.Id)
				rec.Set("radio", idx)
				rec.Set("frequency", f.MHz)
			}
			rec.Set("channel", f.Channel)
			rec.Set("flags", knownFlags(f.Flags, allowedFlags))
			if err := txApp.Save(rec); err != nil {
				return err
			}
		}

		// Whatever frequencies remain are no longer advertised; drop them.
		for _, rec := range byFreq {
			if err := txApp.Delete(rec); err != nil {
				return err
			}
		}
		return nil
	})
}

func syncRadioTxPowers(app core.App, coll *core.Collection, device *core.Record, idx int, powers []IwinfoTxPower) error {
	return app.RunInTransaction(func(txApp core.App) error {
		existing, err := txApp.FindAllRecords("radio_tx_powers",
			dbx.HashExp{"device": device.Id, "radio": idx})
		if err != nil {
			return err
		}
		byDbm := make(map[int]*core.Record, len(existing))
		for _, rec := range existing {
			byDbm[rec.GetInt("dbm")] = rec
		}

		for _, p := range powers {
			rec, ok := byDbm[p.Dbm]
			if ok {
				// Adjust the existing row in place and remove it from the map so it
				// isn't treated as stale below.
				delete(byDbm, p.Dbm)
			} else {
				rec = core.NewRecord(coll)
				rec.Set("device", device.Id)
				rec.Set("radio", idx)
				rec.Set("dbm", p.Dbm)
			}
			rec.Set("mw", p.Mw)
			if err := txApp.Save(rec); err != nil {
				return err
			}
		}

		// Whatever power levels remain are no longer advertised; drop them.
		for _, rec := range byDbm {
			if err := txApp.Delete(rec); err != nil {
				return err
			}
		}
		return nil
	})
}

func syncRadioHtModes(app core.App, coll *core.Collection, device *core.Record, idx int, modes []string) error {
	// Drop modes the schema doesn't know about
	var allowedModes []string
	if field, ok := coll.Fields.GetByName("ht_modes").(*core.SelectField); ok {
		allowedModes = field.Values
	}
	modes = knownFlags(modes, allowedModes)

	return app.RunInTransaction(func(txApp core.App) error {
		existing, err := txApp.FindAllRecords("radio_ht_modes",
			dbx.HashExp{"device": device.Id, "radio": idx})
		if err != nil {
			return err
		}

		if len(modes) == 0 {
			for _, rec := range existing {
				if err := txApp.Delete(rec); err != nil {
					return err
				}
			}
			return nil
		}

		var rec *core.Record
		if len(existing) > 0 {
			rec = existing[0]
			// Drop duplicates predating the unique index on (device, radio).
			for _, dup := range existing[1:] {
				if err := txApp.Delete(dup); err != nil {
					return err
				}
			}
		} else {
			rec = core.NewRecord(coll)
			rec.Set("device", device.Id)
			rec.Set("radio", idx)
		}
		rec.Set("ht_modes", modes)
		return txApp.Save(rec)
	})
}

// knownFlags returns the subset of flags that appear in allowed, preserving
// order. When allowed is empty no filtering is applied.
func knownFlags(flags, allowed []string) []string {
	if len(allowed) == 0 {
		return flags
	}
	kept := make([]string, 0, len(flags))
	for _, f := range flags {
		if slices.Contains(allowed, f) {
			kept = append(kept, f)
		}
	}
	return kept
}

// returns band only if the collection's band field accepts it.
// to ensure we don't block savingin because someone has a 60 GHz device.
func acceptedBand(coll *core.Collection, band string) string {
	if band == "" {
		return ""
	}
	if field, ok := coll.Fields.GetByName("band").(*core.SelectField); ok &&
		!slices.Contains(field.Values, band) {
		return ""
	}
	return band
}

type WifiRecord struct {
	Record *core.Record
}

// radioReport is what one monitoring payload says about a device's radios.
type radioReport struct {
	radios map[int]Radio
	// current is false for a spool file the agent replayed.
	current bool
	// complete is true only for the OpenSoho dump, which lists every UCI
	// wifi-device rather than only the radios with an AP up.
	complete bool
}

// bandAdvertised reports whether the radio's advertised frequencies back up
// this band. A radio that has never advertised any does not, so the band the
// device reports wins - otherwise a wrong band deadlocks: no SSID reaches the
// radio, so it never comes up, so it never advertises anything to correct it
// with. A lookup failure counts as backing, so a database error changes
// nothing.
func bandAdvertised(app core.App, device string, radio int, band string) bool {
	bands, err := advertisedBands(app, device, radio)
	if err != nil {
		return true
	}
	return slices.Contains(bands, band)
}

// updateRadios reconciles a device's radio rows with one monitoring payload.
// current is false for a spool file the agent replayed: it describes a past
// moment, so it may not speak for the present. complete is true only for the
// OpenSoho dump, which lists every UCI wifi-device; the interface list only
// shows radios with an AP up, so a radio missing there is not a radio gone.
func updateRadios(device *core.Record, app core.App, newradios map[int]Radio, current bool, complete bool) {
	// Nil means no radio data was sent, so return immediately
	// Empty means no radios present, so continue
	if newradios == nil {
		return
	}

	// Radio has radio number as index, it is not an index in a list.
	// Function modifies the existing newradios list, important for tests
	oldradios, err := app.FindAllRecords("radios", dbx.HashExp{"device": device.GetString("id")})
	if err != nil {
		fmt.Println(err)
		return
	}

	deviceConfigApplied := records.NewDevice(device).IsConfigApplied()

	// Loop over the existing (old) radios for this device, and update if not found.
	// Update the MAC address and set it to enabled
	for _, oldradio := range oldradios {
		fmt.Println("oldradio:", oldradio)
		oldradionum := oldradio.GetInt("radio")
		if newradio, ok := newradios[oldradionum]; ok {
			// Old radio exists within the updated list (newradios)
			fmt.Println("EXISTS", newradio, oldradio)
			dirty := false
			if current && deviceConfigApplied && oldradio.GetBool("enabled") == false {
				oldradio.Set("enabled", true)
				dirty = true
			}
			// Take the device's band when we have none, or when the one we
			// have is not a band this radio advertises - a wrong band would
			// otherwise stick forever. A band the radio supports is left alone,
			// so a user's pick stands.
			if reported := acceptedBand(oldradio.Collection(), newradio.Band); reported != "" {
				stored := oldradio.GetString("band")
				if stored != reported &&
					!bandAdvertised(app, oldradio.GetString("device"), oldradionum, stored) {
					oldradio.Set("band", reported)
					dirty = true
				}
			}
			// tx_power_mode is a required field; rows created before it existed
			// hold an empty value that fails validation on save. Normalise the
			// empty value (which means auto) so the record can be saved again.
			mode := oldradio.GetString("tx_power_mode")
			if mode == "" {
				oldradio.Set("tx_power_mode", "auto")
				mode = "auto"
				dirty = true
			}
			// In auto mode the txpower option is omitted and the driver picks the
			// power; record the value it reports so tx_power reflects what the
			// radio is actually transmitting at. Never overwrite a value the user
			// pinned in dBm/mW mode.
			if current && mode == "auto" && newradio.TxPower > 0 &&
				oldradio.GetInt("tx_power") != newradio.TxPower {
				oldradio.Set("tx_power", newradio.TxPower)
				dirty = true
			}
			if dirty {
				if err := app.Save(oldradio); err != nil {
					fmt.Println("Failed to update radio:", err)
				}
			}
			delete(newradios, oldradionum)
		} else {
			fmt.Println("Not in list:", oldradio)
			// Old radio does not exist within the updated list
			if current && complete && deviceConfigApplied && oldradio.GetBool("enabled") == true {
				oldradio.Set("enabled", false)
				err := app.Save(oldradio)
				if err != nil {
					fmt.Println("Failed to mark radio as disabled:", err)
				}
			}
		}
	}

	if len(newradios) == 0 || !current {
		// A replayed snapshot says what was there then, not what is there now.
		return
	}
	radiocollection, err := app.FindCachedCollectionByNameOrId("radios")
	if err != nil {
		fmt.Println("Failed to find radio collection")
	}

	for numradio, radio := range newradios {
		fmt.Println(numradio, radio, device.GetString("id"))
		record := core.NewRecord(radiocollection)
		record.Set("device", device.GetString("id"))
		record.Set("radio", numradio)
		if radio.Frequency > 0 {
			// Only store frequencies form enabled radios
			record.Set("frequency", radio.Frequency)
		}
		if band := acceptedBand(radiocollection, radio.Band); band != "" {
			record.Set("band", band)
		}
		record.Set("enabled", !radio.Disabled)
		// New radios default to auto power; store the reported value (in dBm) so
		// tx_power reflects what the driver chose.
		record.Set("tx_power_mode", "auto")
		if radio.TxPower > 0 {
			record.Set("tx_power", radio.TxPower)
		}
		if err := app.Save(record); err != nil {
			app.Logger().Error("Failed to save radio",
				"device", device.GetString("id"), "radio", numradio, "error", err)
		}
	}
}

func generateLedConfig(led *core.Record) string {
	name := led.GetString("name")
	return fmt.Sprintf(`
config led 'led_%s'
        option name '%s'
        option sysfs '%s'
        option trigger '%s'
`, strings.ToLower(name), name, led.GetString("led_name"), led.GetString("trigger"))
}

// resolveRadioBand returns the band to configure a radio on, or "" when
// undeterminable. In order of authority: the pinned frequency's band, the
// user's band, the one band the device advertised. That last gives an untouched
// radio a band at all. A radio advertising several stays unpinned.
func resolveRadioBand(app core.App, radio *core.Record) string {
	if band := records.NewRadio(radio).Band(); len(band) > 0 {
		return band
	}
	bands, err := advertisedBands(app, radio.GetString("device"), radio.GetInt("radio"))
	if err != nil || len(bands) != 1 {
		return ""
	}
	return bands[0]
}

func generateRadioConfig(app core.App, radio *core.Record, country_code string) string {

	band := resolveRadioBand(app, radio)

	frequency_txt := "        option channel 'auto'\n"
	psc_txt := ""
	if radio.GetBool("auto_frequency") != true {
		frequency := radio.GetInt("frequency")
		channel, channelOk := frequencyToChannel(frequency)
		if channelOk {
			frequency_txt = fmt.Sprintf("        option channel '%d'\n", channel)
		}
		if frequency > 0 && (!channelOk || frequencyToUciBand(frequency) == "") {
			// frequencyplan couldn't map this frequency; falling through to
			// 'auto' would silently move the radio off what the UI shows, so
			// log it instead of letting it pass unnoticed.
			app.Logger().Error("Radio frequency does not map to a channel/band; emitting auto",
				"device", radio.GetString("device"), "radio", radio.GetInt("radio"), "frequency", frequency)
		}
	} else if band == "6" {
		// Clients scan only the Preferred Scanning Channels; keep ACS on them.
		psc_txt = "        list hostapd_options 'acs_exclude_6ghz_non_psc=1'\n"
	}

	band_txt := ""
	if uciband := bandToUciBand(band); len(uciband) > 0 {
		band_txt = fmt.Sprintf("        option band '%[1]s'\n", uciband)
	}

	htmode := radio.GetString("htmode")
	if htmode == "" {
		// "Auto" is spelled by leaving the option out, which lands the radio on
		// the driver's narrowest default; fill in what it advertised instead.
		htmode = defaultHtMode(app, radio.GetString("device"), radio.GetInt("radio"), band)
	}
	htmode_txt := ""
	if len(htmode) > 0 {
		htmode_txt = fmt.Sprintf("        option htmode '%[1]s'\n", htmode)
	}

	country_txt := ""
	if len(country_code) > 0 {
		country_txt = fmt.Sprintf("        option country '%[1]s'\n", country_code)
	}

	// txpower in UCI is always dBm. mW mode is translated via the device's
	// advertised radio_tx_powers table; anything else omits the option so the
	// driver picks the power ("auto" is not a valid UCI value).
	txpower_txt := ""
	switch radio.GetString("tx_power_mode") {
	case "dBm":
		txpower_txt = fmt.Sprintf("        option txpower '%d'\n", radio.GetInt("tx_power"))
	case "mW":
		if dbm, found, _ := lookupTxPowerDbm(app, radio.GetString("device"),
			radio.GetInt("radio"), radio.GetInt("tx_power")); found {
			txpower_txt = fmt.Sprintf("        option txpower '%d'\n", dbm)
		}
	}

	return fmt.Sprintf(`
config wifi-device 'radio%[1]d'
%[2]s%[7]s%[6]s%[3]s%[4]s%[5]s`, radio.GetInt("radio"), frequency_txt, country_txt, htmode_txt, txpower_txt, band_txt, psc_txt)
}

func getRadiosForDevice(device *core.Record, app core.App) ([]*core.Record, error) {
	records := []*core.Record{}
	err := app.RecordQuery("radios").AndWhere(dbx.HashExp{"device": device.GetString("id")}).OrderBy("radio ASC").All(&records)
	return records, err
}

func generateRadioConfigs(device *core.Record, app core.App) string {
	countryrecord, err := app.FindFirstRecordByData("settings", "name", "country")
	country := ""
	if err == nil {
		country = countryrecord.GetString("value")
	}
	output := ""
	records, err := getRadiosForDevice(device, app)
	if err != nil {
		fmt.Println("Error finding Radios", err)
		return ""
	}
	for _, record := range records {
		output += generateRadioConfig(app, record, country)

	}
	return output
}

func getVlan(wifi *core.Record, app core.App) string {
	errs := app.ExpandRecord(wifi, []string{"network"}, nil)
	if len(errs) > 0 {
		log.Println(errs)
		return "lan"
	}
	networkentry := wifi.ExpandedOne("network")
	if networkentry == nil {
		return "lan"
	}
	networkname := networkentry.GetString("name")
	if len(networkname) == 0 {
		return "lan"
	}
	return networkname
}

func generateOpenWispConfig() string {
	return fmt.Sprintf(`
config controller 'http'
        option enabled 'monitoring'
        option interval '30'
`)
}

func generateMonitoringConfig() string {
	return fmt.Sprintf(`
config monitoring 'monitoring'
        option interval '15'
        option monitored_interfaces '*'
        option max_retries '5'
        option required_memory '0.10'
`)
}

func JoinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func generateSshKeyConfig(app core.App) string {
	keys, err := app.FindAllRecords("ssh_keys")
	if err != nil {
		fmt.Println(err)
		return ""
	}
	output := []string{}
	for _, key := range keys {
		output = append(output, strings.TrimSpace(key.GetString("key")))
	}
	return JoinLines(output)
}

func getTimeAdvertisementValues(vta string) (int, string) {
	vta_flag := 0
	if len(vta) > 0 && vta != "Disabled" {
		vta_flag = 2
	}
	return vta_flag, GetTzData(vta)
}

// uciQuote escapes a value for inclusion inside a single-quoted UCI option.
func uciQuote(value string) string {
	return strings.ReplaceAll(value, "'", `'\''`)
}

func generateWifiConfig(wifirecord WifiRecord, wifiid int, radio uint, app core.App, device *core.Record, radioProxy *records.Radio, has6GHzSibling bool) (string, bool) {
	wifi := wifirecord.Record

	ssid := wifi.GetString("ssid")
	key := wifi.GetString("key")
	encryption := wifi.GetString("encryption")

	if len(encryption) == 0 {
		encryption = "psk2+ccmp"
	}

	if radioProxy != nil && radioProxy.IsBand6GHz() {
		encryption = records.EncryptionFor6GHz(encryption)
	}

	ifaceName := fmt.Sprintf("wifi_%d_radio%d", wifiid, radio)
	vlanName := getVlan(wifi, app)

	steeringconfig, err := generateMacClientSteeringConfig(app, wifi, device)
	if err != nil {
		fmt.Println("Steering error:", err)
	}

	// Client specific PSKs are WPA2 only, and 6GHz radios are forced to SAE.
	var clientpsks []*core.Record
	if radioProxy == nil || !radioProxy.IsBand6GHz() {
		clientpsks = findClientPsksForWifi(app, wifi)
	}
	clientpskconfig := generateHostApdPsk(app, clientpsks, ifaceName)
	vta_flag, vta_tz := getTimeAdvertisementValues(wifi.GetString("ieee80211v_time_advertisement"))

	rDeadLine := max(1000, wifi.GetInt("ieee80211r_reassoc_deadline"))
	dtim := maxInt(1, wifi.GetInt("dtim_period"))

	disabled := 0
	if !wifi.GetBool("enabled") {
		disabled = 1
	}

	// wnm_sleep_mode/proxy_arp/bss_transition are only understood by the
	// "full" wpad packages - wpad-basic-* rejects them with "unknown
	// configuration item", which in turn disables the SSID/radio. Only
	// emit each option when it's enabled (i.e. not at its default 'off'
	// value) so wpad-basic installs are unaffected unless the feature is
	// actually turned on.
	var v80211vOptions strings.Builder
	if wifi.GetBool("ieee80211v_wnm_sleep_mode") {
		v80211vOptions.WriteString("        option wnm_sleep_mode '1'\n")
		v80211vOptions.WriteString("        option wnm_sleep_mode_no_keys '0'\n")
	}
	if wifi.GetBool("ieee80211v_proxy_arp") {
		v80211vOptions.WriteString("        option proxy_arp '1'\n")
	}
	if wifi.GetBool("ieee80211v_bss_transition") {
		v80211vOptions.WriteString("        option bss_transition '1'\n")
	}
	ieee80211vOptions := v80211vOptions.String()

	// Advertise the 6GHz radio/ssid via Reduced Neighbor Reports.
	rnrOption := ""
	if has6GHzSibling && radioProxy != nil && !radioProxy.IsBand6GHz() {
		rnrOption = "        option rnr '1'\n"
	}

	// Without dynamic_vlan, OpenWRT does not pass vlan_no_bridge to hostapd,
	// so hostapd puts the per-VLAN interfaces in its own 'brvlan<vid>'
	// bridges while netifd adds them to the wifi-vlan network. Whichever
	// is last wins, leaving clients in a bridge without uplink. '1' keeps
	// clients without a VLAN on the iface network.
	dynamicVlanOption := ""
	if clientPsksHaveVlan(clientpsks) {
		dynamicVlanOption = "        option dynamic_vlan '1'\n"
	}

	// The band is unknown until the device has reported its radios, in which
	// case OpenWrt's default mobility domain is used.
	mobilityDomainOption := ""
	if wifi.GetBool("ieee80211r") && radioProxy != nil {
		bands := radioBandCandidates(app, radioProxy.ProxyRecord())
		if domain := getMobilityDomain(app, wifi, device, bands); domain != "" {
			mobilityDomainOption = fmt.Sprintf("        option mobility_domain '%s'\n", domain)
		}
	}

	return fmt.Sprintf(`
config wifi-iface '%s'
        option device 'radio%d'
        option network '%s'
        option disabled '%d'
        option mode 'ap'
        option ssid '%s'
        option encryption '%s'
        option key '%s'
        option hidden '%d'
        option isolate '%d'
        option ieee80211k '%d'
        option ieee80211r '%d'
        option reassociation_deadline '%d'
        option time_advertisement '%d'
        option time_zone '%s'
%s        option dtim_period '%d'
        option ft_over_ds '0'
        option ft_psk_generate_local '%d'
%s%s%s%s%s`,
			ifaceName, radio, vlanName, disabled,
			uciQuote(ssid), encryption, uciQuote(key),
			wifi.GetInt("hidden"),
			wifi.GetInt("isolate_clients"),
			wifi.GetInt("ieee80211k"),
			wifi.GetInt("ieee80211r"),
			rDeadLine,
			vta_flag, vta_tz,
			ieee80211vOptions,
			dtim,
			ftPskGenerateLocal(encryption),
			mobilityDomainOption, rnrOption, dynamicVlanOption,
			steeringconfig, clientpskconfig),
		len(clientpskconfig) > 0
}

// ftPskGenerateLocal mirrors OpenWrt's default: FT keys can only be derived
// locally from a static PSK. SAE PMKs are per-session, so SAE (including
// transition mode) needs the R0KH/R1KH exchange OpenWrt sets up when this is 0.
func ftPskGenerateLocal(encryption string) int {
	switch strings.SplitN(encryption, "+", 2)[0] {
	case "psk", "psk2", "psk-mixed":
		return 1
	}
	return 0
}

func createConfigTar(files map[string]string) ([]byte, string, error) {
	var buf bytes.Buffer

	gzWriter := gzip.NewWriter(&buf)
	defer gzWriter.Close()

	tarWriter := tar.NewWriter(gzWriter)
	defer tarWriter.Close()

	var filenames []string
	for filename := range files {
		filenames = append(filenames, filename)
	}

	sort.Strings(filenames)
	executables := []string{"etc/hotplug.d/openwisp/opensoho", "etc/hotplug.d/openwisp/opensoho-poe"}

	for _, filePath := range filenames {
		var mode int64 = 0644
		// TODO ugly hardcoded but works for now
		if slices.Contains(executables, filePath) {
			mode = 0755
		}
		fileBytes := []byte(files[filePath])

		header := &tar.Header{
			Name: filePath,
			Size: int64(len(fileBytes)),
			Mode: mode,
		}

		// Write header and file content to tar archive
		if err := tarWriter.WriteHeader(header); err != nil {
			return nil, "", err
		}
		if _, err := tarWriter.Write(fileBytes); err != nil {
			return nil, "", err
		}
	}

	if err := tarWriter.Close(); err != nil {
		return nil, "", err
	}
	if err := gzWriter.Close(); err != nil {
		return nil, "", err
	}

	// Compress
	tarGzData := buf.Bytes()

	// Compute MD5 checksum
	md5Checksum := md5.Sum(tarGzData)
	md5Hex := hex.EncodeToString(md5Checksum[:])

	return tarGzData, md5Hex, nil
}

func generateHostnameConfig(device *core.Record) string {
	output := fmt.Sprintf(`
config system 'system'
        option hostname '%[1]s'
`, normalizeHostname(device.GetString("name")))

	return output
}

func generateLedConfigs(leds []*core.Record) string {
	output := ""
	for _, led := range leds {
		fmt.Println(led)
		output += generateLedConfig(led)
	}

	return output
}

// findWifiAps returns every wifi_aps record that puts the SSID on the device,
// oldest first. There can be several, e.g. one per band.
func findWifiAps(app core.App, wifi *core.Record, device *core.Record) ([]*core.Record, error) {
	return app.FindRecordsByFilter(
		"wifi_aps",
		"device ~ {:device} && wifi ~ {:wifi}",
		"created,id", 0, 0,
		dbx.Params{"device": device.Id, "wifi": wifi.Id},
	)
}

func isWifiEnabledOnBand(wifi WifiRecord, band string, device *core.Record, app core.App) bool {
	aps, err := findWifiAps(app, wifi.Record, device)
	if err != nil {
		return false
	}
	for _, ap := range aps {
		if slices.Contains(ap.GetStringSlice("band"), band) {
			return true
		}
	}
	return false
}

// getMobilityDomain returns the 802.11r mobility domain configured for the SSID
// on the device for any of the given bands. The oldest matching record that has
// one wins. Empty means OpenWrt's default, which is derived from the SSID.
func getMobilityDomain(app core.App, wifi *core.Record, device *core.Record, bands []string) string {
	aps, err := findWifiAps(app, wifi, device)
	if err != nil {
		return ""
	}
	for _, ap := range aps {
		domain := ap.GetString("mobility_domain")
		if domain == "" {
			continue
		}
		for _, band := range ap.GetStringSlice("band") {
			if slices.Contains(bands, band) {
				return domain
			}
		}
	}
	return ""
}

// radioBandCandidates returns the bands a radio can serve an SSID on: the one
// it is on when that is settled, else every band it advertises. Unlike
// resolveRadioBand this need not pick just one - an SSID only asks whether the
// radio has the band, and a switchable radio has them all.
func radioBandCandidates(app core.App, radio *core.Record) []string {
	if band := records.NewRadio(radio).Band(); len(band) > 0 {
		return []string{band}
	}
	bands, err := advertisedBands(app, radio.GetString("device"), radio.GetInt("radio"))
	if err != nil {
		return nil
	}
	return bands
}

// isWifiEnabledOnAnyBand reports whether the SSID is wanted on any of the bands
// the radio can serve.
func isWifiEnabledOnAnyBand(wifi WifiRecord, bands []string, device *core.Record, app core.App) bool {
	for _, band := range bands {
		if isWifiEnabledOnBand(wifi, band, device, app) {
			return true
		}
	}
	return false
}

func generateWifiConfigs(wifis []WifiRecord, numradios uint, app core.App, device *core.Record) (string, bool) {
	radios, _ := getRadiosForDevice(device, app)
	output := ""
	glob_has_vlan_config := false
	for i, wifi := range wifis {
		// Does this SSID land on an enabled 6GHz radio at all? If so, the
		// lower-band interfaces below advertise it via RNR (option 1).
		has6GHzSibling := false
		for _, r := range radios {
			if !r.GetBool("enabled") || !records.NewRadio(r).IsBand6GHz() {
				continue
			}
			if isWifiEnabledOnAnyBand(wifi, radioBandCandidates(app, r), device, app) {
				has6GHzSibling = true
				break
			}
		}

		for j := range numradios {
			fmt.Println(wifi)

			var radio *core.Record
			for _, r := range radios {
				if r.GetInt("radio") == int(j) {
					radio = r
					break
				}
			}
			// No detailed radio data yet: emit on every radio.
			var radioProxy *records.Radio
			if radio != nil {
				if !radio.GetBool("enabled") {
					continue
				}
				radioProxy = records.NewRadio(radio)
				if !isWifiEnabledOnAnyBand(wifi, radioBandCandidates(app, radio), device, app) {
					continue
				}
			}
			config_output, has_vlan_config := generateWifiConfig(wifi, i, j, app, device, radioProxy, has6GHzSibling)
			output += config_output
			glob_has_vlan_config = glob_has_vlan_config || has_vlan_config
		}
	}
	return output, glob_has_vlan_config
}

func hexToPocketBaseID(hexStr string) (string, error) {
	// Convert hex string to bytes
	bytes, err := hex.DecodeString(hexStr)
	if err != nil {
		return "", err
	}

	// Ensure the byte array is exactly 16 bytes (PocketBase requirement)
	if len(bytes) != 16 {
		return "", fmt.Errorf("invalid length: keys must be 16 bytes")
	}
	bigInt := new(big.Int).SetBytes(bytes)

	// Convert to Base36, left-padded to 15 characters. Padding keeps this
	// deterministic for near-zero keys, whose base36 text would otherwise be
	// shorter than 15 chars and panic on the slice below.
	//
	// This only keeps the leading ~77 of the key's 128 bits, so distinct
	// keys can collide on the resulting id - callers must not treat an id
	// match as proof of key ownership. See handleDeviceRegistration, which
	// re-checks the full key with security.Equal.
	txt := bigInt.Text(36)
	if len(txt) < 15 {
		txt = strings.Repeat("0", 15-len(txt)) + txt
	}
	return txt[0:15], nil
}
func getDeviceRecord(e *core.RequestEvent, key string) (*core.Record, error) {
	record, err := authenticateDevice(e, key)
	if err != nil {
		markDeviceBlocked(e, err)
	}
	return record, err
}

// markDeviceBlocked flags the device named by the request's {device_uuid} as
// "blocked": it still checks in, but can't authenticate (e.g. its key changed
// or no longer matches). last_seen is bumped so updateDeviceHealth doesn't
// flip it to unhealthy while it keeps trying; once it stops checking in it
// becomes unhealthy as usual. Nothing else (ip_address, ...) is taken from an
// unauthenticated request.
func markDeviceBlocked(e *core.RequestEvent, authErr error) {
	device_uuid := e.Request.PathValue("device_uuid")
	if device_uuid == "" {
		return
	}
	record, err := e.App.FindFirstRecordByData("devices", "uuid", device_uuid)
	if err != nil {
		return
	}
	e.App.Logger().Warn("Device authentication failed: device blocked",
		"device", record.GetString("name"),
		"uuid", device_uuid,
		"reason", authErr.Error(),
		"userIP", e.RealIP(),
		"path", e.Request.URL.Path)
	record.Set("last_seen", time.Now())
	record.Set("health_status", "blocked")
	if err := e.App.Save(record); err != nil {
		fmt.Println("could not mark device blocked", err)
	}
}

func authenticateDevice(e *core.RequestEvent, key string) (*core.Record, error) {
	if len(key) != 32 {
		e.App.Logger().Warn("Device authentication failed: key not valid, expected 32 characters",
			"keyLength", len(key),
			"userIP", e.RealIP(),
			"path", e.Request.URL.Path)
		return nil, fmt.Errorf("Key not valid")
	}
	pbID, err := hexToPocketBaseID(key)
	if err != nil {
		return nil, fmt.Errorf("Key not hex")
	}
	record, err := e.App.FindRecordById("devices", pbID)
	if err != nil {
		return nil, fmt.Errorf("Device not known")
	}
	if !security.Equal(record.GetString("key"), key) {
		return nil, fmt.Errorf("Key not allowed")
	}
	// Successful authentication means the device is alive and online
	fmt.Println("UpdateLastSeen")
	if updateLastSeen(e, record) != nil {
		fmt.Println("could not update last seen")
		// Let's not make this an error for now
	}

	return record, nil
}

func getWifiRecord(app core.App, ssid string) (*core.Record, error) {
	return app.FindFirstRecordByData("wifi_ssids", "ssid", ssid)
}

// Returns true when:
// * All == true: One device needs to be offline (found in the set)
// * All == false: All devices need to be offline (found in the set)
func isUnHealthyQuorumReached(unhealthyfullset map[string]struct{}, subset []string, all bool) bool {
	quorum := 1
	count := 0
	if all == false {
		quorum = len(subset)
	}
	for _, device := range subset {
		if _, found := unhealthyfullset[device]; found == true {
			count = count + 1
			if count == quorum {
				return true
			}
		}
	}
	return false
}

func CIDRToMask(prefix int) (string, error) {
	if prefix < 0 {
		prefix = 0
	}
	if prefix > 32 {
		prefix = 32
	}

	mask := net.CIDRMask(prefix, 32)
	ip := net.IP(mask)
	return ip.String(), nil
}

func lastOctet(ipStr string) (byte, error) {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return 0, errors.New("invalid IP address")
	}

	ip4 := ip.To4()
	if ip4 == nil {
		return 0, errors.New("not an IPv4 address")
	}

	return ip4[3], nil
}

func replaceLastOctet(ip_range string, device_ip string) (string, error) {
	ip := net.ParseIP(ip_range)
	if ip == nil {
		return "", errors.New("invalid IP address")
	}

	ip4 := ip.To4()
	if ip4 == nil {
		return "", errors.New("not an IPv4 address")
	}

	newOctet, err := lastOctet(device_ip)
	if err != nil {
		return "", err
	}

	ip4[3] = newOctet
	return ip4.String(), nil
}

func IsFeatureApplied(record *core.Record, target string) bool {
	values := record.GetStringSlice("apply")
	for _, v := range values {
		if strings.EqualFold(v, target) {
			return true
		}
	}
	return false
}

func generateDhcpConfigForDeviceVLAN(vlanname string, masksize int) string {
	// Should not occur, but extra safety
	if vlanname == "" || vlanname == "lan" || vlanname == "wan" {
		fmt.Println("Not a configurable vlan")
		return ""
	}
	if masksize > 24 {
		fmt.Println("Subnet too small for the DHCP config")
		return ""
	}
	return fmt.Sprintf(`
config dhcp '%[1]s'
        option interface '%[1]s'
        option start '100'
        option limit '150'
        option leasetime '12h'
`, vlanname)
}

func generateDhcpConfigForDevice(app core.App, device *core.Record, vlan *core.Record) string {
	vlangateway := vlan.GetString("gateway")
	if vlangateway == "" || vlangateway != device.Id {
		fmt.Println("Not a gateway")
		return ""
	}
	vlanname := vlan.GetString("name")
	vlancidr := vlan.GetString("gateway_ip_config")
	if vlancidr == "" {
		return ""
	}
	_, ipNet, err := net.ParseCIDR(vlancidr)
	if err != nil {
		fmt.Println("Invalid CIDR")
		return ""
	}
	prefixsize, _ := ipNet.Mask.Size()
	return generateDhcpConfigForDeviceVLAN(vlanname, prefixsize)
}

func normalizeDhcpReservationHostname(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) == 0 || len(value) > 63 || !validHostnameLabelRegexp.MatchString(value) {
		return "", errors.New("hostname must be a valid single-label hostname")
	}
	return strings.ToLower(value), nil
}

func normalizeDhcpReservationMAC(value string) (string, error) {
	mac, err := net.ParseMAC(strings.TrimSpace(value))
	if err != nil || len(mac) != 6 {
		return "", errors.New("MAC address must contain six octets")
	}
	allZero := true
	for _, octet := range mac {
		allZero = allZero && octet == 0
	}
	if allZero || mac[0]&1 != 0 {
		return "", errors.New("MAC address must be a non-zero unicast address")
	}
	return strings.ToUpper(mac.String()), nil
}

// normalizeClientMAC returns mac in lower case with colon separators, so the
// same client can't end up in the clients collection twice with different
// casing (the unique index on mac_address is case sensitive). Values that
// don't parse are only trimmed and lowercased, leaving the field pattern to
// reject them.
func normalizeClientMAC(value string) string {
	value = strings.TrimSpace(value)
	if mac, err := net.ParseMAC(value); err == nil && len(mac) == 6 {
		return mac.String()
	}
	return strings.ToLower(value)
}

func normalizeDhcpReservationIP(value string) (string, error) {
	ip := net.ParseIP(strings.TrimSpace(value))
	ip4 := ip.To4()
	if ip4 == nil || ip4[0] == 0 || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsMulticast() || ip4.Equal(net.IPv4bcast) {
		return "", errors.New("IP address must be a usable IPv4 host address")
	}
	return ip4.String(), nil
}

func generateStaticDhcpReservation(reservation *core.Record) string {
	name, nameErr := normalizeDhcpReservationHostname(reservation.GetString("hostname"))
	mac, macErr := normalizeDhcpReservationMAC(reservation.GetString("mac_address"))
	if nameErr != nil || macErr != nil {
		return ""
	}
	output := fmt.Sprintf(`
config host 'opensoho_%s'
        option name '%s'
        list mac '%s'
`, reservation.Id, uciQuote(name), mac)
	// The IP address is optional: without it the host section only maps the
	// hostname to the MAC address.
	if strings.TrimSpace(reservation.GetString("ip_address")) == "" {
		return output
	}
	ip, ipErr := normalizeDhcpReservationIP(reservation.GetString("ip_address"))
	if ipErr != nil {
		return ""
	}
	return output + fmt.Sprintf("        option ip '%s'\n", ip)
}

func generateStaticDhcpReservations(app core.App, device *core.Record) string {
	if _, err := app.FindCachedCollectionByNameOrId("dhcp_reservations"); err != nil {
		return ""
	}
	reservations, err := app.FindRecordsByFilter(
		"dhcp_reservations",
		"dhcp_server ~ {:dhcpServer}",
		"hostname", 0, 0,
		dbx.Params{"dhcpServer": device.Id},
	)
	if err != nil {
		fmt.Println(err)
		return ""
	}
	var output strings.Builder
	for _, reservation := range reservations {
		output.WriteString(generateStaticDhcpReservation(reservation))
	}
	return output.String()
}

func generateDhcpConfig(app core.App, device *core.Record) string {
	vlans, err := app.FindRecordsByFilter(
		"vlan",                           // collection
		"name != 'wan' && name != 'lan'", // filter
		"created",                        // sorting by creation time is the most stable
		0,                                // limit
		0,                                // offset
	)

	if err != nil {
		fmt.Println(err)
		return ""
	}

	output := ""
	for _, vlan := range vlans {
		output += generateDhcpConfigForDevice(app, device, vlan)
	}
	output += generateStaticDhcpReservations(app, device)
	return output
}

type PortTaggingConfig struct {
	Port string
	Mode string
}

func getPortTagConfigForVlan(vlanId string, portConfig *core.Record) string {
	untagged := portConfig.GetString("untagged")
	if len(untagged) > 0 && untagged == vlanId {
		return "u*"
	}
	if portConfig.GetBool("trunk") == true {
		return "t"
	}
	tagged := portConfig.GetStringSlice("tagged")
	if slices.Contains(tagged, vlanId) {
		return "t"
	}
	return ""
}

// By default lan is untagged, all others are tagged
func generateFullTaggingMap(app core.App, ports []*core.Record, vlans []*core.Record) map[string][]PortTaggingConfig {
	for _, port := range ports {
		errs := app.ExpandRecord(port, []string{"config"}, nil)
		if len(errs) > 0 {
			fmt.Println(errs)
		}
	}
	fullmap := make(map[string][]PortTaggingConfig)
	// First populate the full matrix
	for _, vlan := range vlans {
		vlanname := vlan.GetString("name")
		defaultmode := "t"
		if vlanname == "lan" {
			defaultmode = "u*"
		}
		fullmap[vlan.Id] = generateTaggingMap(app, ports, defaultmode, vlan.Id)
	}
	return fullmap
}

func generateTaggingMap(app core.App, ports []*core.Record, defaultmode string, vlanConfigId string) []PortTaggingConfig {
	sort.Slice(ports, func(i, j int) bool {
		return ports[i].GetString("name") < ports[j].GetString("name")
	})
	config := make([]PortTaggingConfig, len(ports))
	for i, port := range ports {
		mode := defaultmode
		if len(port.GetString("config")) > 0 {
			errs := app.ExpandRecord(port, []string{"config"}, nil)
			if len(errs) > 0 {
				fmt.Println(errs)
			}
			mode = getPortTagConfigForVlan(vlanConfigId, port.ExpandedOne("config"))
		}
		config[i] = PortTaggingConfig{Port: port.GetString("name"), Mode: mode}
	}
	return config
}

// Currently all of them are the same mode
func generatePortTaggingConfig(app core.App, portsconfig []PortTaggingConfig) string {
	// TODO add the full map here
	// Sort the static records
	sort.Slice(portsconfig, func(i, j int) bool {
		return portsconfig[i].Port < portsconfig[j].Port
	})

	portslist := ""
	for _, portconfig := range portsconfig {
		if len(portconfig.Mode) > 0 {
			portslist += fmt.Sprintf("        list ports '%s:%s'\n", portconfig.Port, portconfig.Mode)
		}
	}
	return portslist
}

func generateInterfaceVlanConfig(app core.App, device *core.Record, bridgeConfig *core.Record, vlanConfig *core.Record, taggingConfig []PortTaggingConfig) string {
	vlanname := vlanConfig.GetString("name")
	vlanid := vlanConfig.GetInt("number")
	gatewayid := vlanConfig.GetString("gateway")
	cidr := ""

	if len(gatewayid) > 0 && gatewayid == device.Id {
		cidr = vlanConfig.GetString("gateway_ip_config")
	}

	return generateInterfaceVlanConfigInt(app, bridgeConfig, vlanname, vlanid, cidr, taggingConfig)
}

func isValidVlanNumber(vlanid int) bool {
	return !(vlanid < 1 || vlanid > 4094)
}

func generateInterfaceVlanConfigInt(app core.App, bridgeConfig *core.Record, vlanname string, vlanid int, cidr string, taggingConfig []PortTaggingConfig) string {
	// TODO we might already have the port config map available around here, since we want to pass it to the portTaggingConfig
	if (!isValidVlanNumber(vlanid)) || len(vlanname) == 0 {
		return ""
	}
	errs := app.ExpandRecord(bridgeConfig, []string{"ethernet"}, nil)
	if len(errs) > 0 {
		fmt.Printf("failed to expand: %v", errs)
		return ""
	}
	bridgename := bridgeConfig.GetString("name")
	if bridgename == "" {
		// TODO Maybe we actually want this to be an error
		bridgename = "br-lan"
	}
	//mode := "t"
	intfmode := "\n        option proto 'none'"

	// Avoid overwriting the default LAN configuration
	if len(cidr) > 0 && vlanname != "lan" {
		ipAddr, ipNet, err := net.ParseCIDR(cidr)
		if err == nil {
			prefixsize, _ := ipNet.Mask.Size()
			prefixmask, _ := CIDRToMask(prefixsize)
			intfmode = fmt.Sprintf(`
        option proto 'static'
        option ipaddr '%[1]s'
        option netmask '%[2]s'`, ipAddr, prefixmask)
		} else {
			app.Logger().Warn("Set a valid gateway IP config e.g. '192.168.1.1/24'", "gateway_ip_config", cidr)
		}
	}

	if vlanname == "lan" {
		//mode = "u*"
		intfmode = ""
	}

	// TODO add ip address?
	return fmt.Sprintf(`
config interface '%[1]s'
        option device '%[5]s.%[2]d'%[4]s

config bridge-vlan 'bridge_vlan_%[2]d'
        option device '%[5]s'
        option vlan '%[2]d'
%[3]s`, vlanname, vlanid, generatePortTaggingConfig(app, taggingConfig), intfmode, bridgename)
}

// findBridgeForDevice picks the bridge OpenSOHO should attach VLAN config to.
// If the device has exactly one bridge, that one is used regardless of its
// name (covers routers without WiFi where the bridge may be called 'switch'
// or similar). Otherwise it falls back to the conventional 'br-lan'.
func findBridgeForDevice(app core.App, device *core.Record) (*core.Record, error) {
	bridges, err := app.FindRecordsByFilter("bridges",
		"device = {:device}", "", 0, 0,
		dbx.Params{"device": device.Id})
	if err != nil {
		return nil, err
	}
	if len(bridges) == 1 {
		return bridges[0], nil
	}
	return app.FindFirstRecordByFilter("bridges",
		"name = 'br-lan' && device = {:device}",
		dbx.Params{"device": device.Id})
}

func generateLldpdConfig(app core.App, device *core.Record) string {
	bridge, err := findBridgeForDevice(app, device)
	if err != nil {
		return ""
	}
	if errs := app.ExpandRecord(bridge, []string{"ethernet"}, nil); len(errs) > 0 {
		return ""
	}
	names := []string{}
	for _, port := range bridge.ExpandedAll("ethernet") {
		if name := port.GetString("name"); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	// Hardcode type 4 since we are openwrt routers
	output := "\nconfig lldpd 'config'\n        option lldp_class '4'\n"
	for _, name := range names {
		output += fmt.Sprintf("        list interface '%s'\n", name)
	}
	return output
}

func generateInterfacesConfig(app core.App, device *core.Record) string {
	if false == IsFeatureApplied(device, "vlan") {
		return ""
		/*return `
		config interface 'lan'
		        option device 'br-lan'
		`*/
	}
	bridgeConfig, err := findBridgeForDevice(app, device)
	if err != nil {
		fmt.Println("INTERFACES ERROR", err)
		return ""
	}
	errs := app.ExpandRecord(bridgeConfig, []string{"ethernet"}, nil)
	if len(errs) > 0 {
		fmt.Println("FAILED TO EXPAND:", errs)
		return ""
	}

	// Select all interfaces that are OpenSOHO maintained
	// TODO make LAN vlan ID configurable
	vlans, err := app.FindRecordsByFilter(
		"vlan",          // collection
		"name != 'wan'", // filter
		"created",       // sorting by creation time is the most stable
		0,               // limit
		0,               // offset
	)

	if err != nil {
		fmt.Println(err)
		return ""
	}

	fullmap := generateFullTaggingMap(app, bridgeConfig.ExpandedAll("ethernet"), vlans)
	fmt.Println(fullmap)

	fmt.Printf("LOOPING %v\n", vlans)
	output := ""
	for _, vlan := range vlans {
		output += generateInterfaceVlanConfig(app, device, bridgeConfig, vlan, fullmap[vlan.Id])
	}

	return output
}

// The SSID client steering is simple, it is basically a roaming SSID
func generateSsidClientSteeringConfig(app core.App, device *core.Record) ([]*core.Record, error) {
	// Get all the SSID client steering configurations
	//expanded_ssid := []string{}
	expanded_ssid := []*core.Record{}
	ssid_client_steering, err := app.FindRecordsByFilter("client_steering",
		`method ~{:method}`,
		"", // TODO add sort
		0, 0,
		map[string]any{
			"method": "ssid",
		})
	if err != nil {
		return expanded_ssid, err
	}

	// No Wifi Client steering configurations found
	if len(ssid_client_steering) == 0 {
		return expanded_ssid, nil
	}
	for _, entry := range ssid_client_steering {
		//
		// Check if we're in the whitelist or the whitelisting is currently disabled
		if slices.Contains(entry.GetStringSlice("whitelist"), device.Id) || clientHasWhiteListingDisabled(app, entry) {
			// Expand the SSID
			errs := app.ExpandRecord(entry, []string{"wifi"}, nil)
			if len(errs) > 0 {
				return []*core.Record{}, fmt.Errorf("failed to expand: %v", errs)
			}
			expanded_ssid = append(expanded_ssid, entry.ExpandedAll("wifi")...)
			//expanded_ssid = append(expanded_ssid, entry.GetStringSlice("wifi")...)
		}
	}
	return expanded_ssid, nil
}

func clientHasWhiteListingDisabled(app core.App, client *core.Record) bool {
	whitelisted_devices := client.GetStringSlice("whitelist")

	// These lines could be cached, but for the abstraction, we don't care
	unhealthy_devices, _ /*err*/ := app.FindRecordsByFilter("devices", `health_status!="healthy"`, "", 0, 0, map[string]any{})
	unhealthy_device_ids := make(map[string]struct{}, len(unhealthy_devices))
	for _, device := range unhealthy_devices {
		unhealthy_device_ids[device.Id] = struct{}{}
	}

	// Check whether sufficient whitelisted devices are online
	disable_whitelisting := false
	whitelisting_mode := client.GetString("enable")
	if whitelisting_mode != "Always" {
		disable_whitelisting = isUnHealthyQuorumReached(unhealthy_device_ids, whitelisted_devices, whitelisting_mode == "If all healthy")
	}
	return disable_whitelisting
}

func generateMacClientSteeringConfig(app core.App, wifi *core.Record, device *core.Record) (string, error) {
	expandedclients, err := generateClientSteeringConfigInt(app, wifi, device, "mac blacklist")
	if err != nil {
		return "", err
	}
	if len(expandedclients) > 0 {
		output := "        option macfilter 'deny'\n"
		for _, client := range expandedclients {
			output += fmt.Sprintf("        list maclist '%[1]s'\n", client.GetString("mac_address"))

		}
		return output, nil
	}
	return "", err
}
func generateClientSteeringConfigInt(app core.App, wifi *core.Record, device *core.Record, method string) ([]*core.Record, error) {
	// Select all with the current wifi
	// Exclude if in the whitelist
	expandedclients := []*core.Record{}
	client_steering_for_wifi, err := app.FindRecordsByFilter("client_steering",
		`wifi={:wifi} && whitelist!~{:device} && method ~{:method}`,
		"", // TODO add sort
		0, 0,
		map[string]any{ // params for safe interpolation
			"device": device.Id,
			"wifi":   wifi.Id,
			"method": method,
		})
	if err != nil {
		return expandedclients, err
	}
	// We're on the devices whitelist, so don't block it
	if len(client_steering_for_wifi) == 0 {
		return expandedclients, nil
	}

	for _, client := range client_steering_for_wifi {
		// Check whether sufficient whitelisted devices are online
		if clientHasWhiteListingDisabled(app, client) {
			fmt.Println("Disabling whitelisting")
			continue
		}

		// We need the MAC address of the steered client
		errs := app.ExpandRecord(client, []string{"", "client"}, nil)
		if len(errs) > 0 {
			return expandedclients, fmt.Errorf("failed to expand: %v", errs)
		}

		expandedclients = append(expandedclients, client.ExpandedOne("client"))
	}
	return expandedclients, nil
}

func generateWifiRecordList(app core.App, device *core.Record) ([]*core.Record, error) {
	// Find all wifi_aps records for this device
	wifiApRecords, err := app.FindRecordsByFilter(
		"wifi_aps",
		"device ~ {:device}",
		"", 0, 0,
		dbx.Params{"device": device.Id},
	)
	if err != nil {
		return []*core.Record{}, err
	}

	// Collect unique wifi SSID IDs across all matching wifi_aps records
	wifiIDSet := map[string]struct{}{}
	for _, apRecord := range wifiApRecords {
		for _, wifiID := range apRecord.GetStringSlice("wifi") {
			wifiIDSet[wifiID] = struct{}{}
		}
	}
	wifiIDs := make([]string, 0, len(wifiIDSet))
	for id := range wifiIDSet {
		wifiIDs = append(wifiIDs, id)
	}

	// Get the static Wifi configurations
	wifirecords, err := app.FindRecordsByIds("wifi_ssids", wifiIDs)
	if err != nil {
		return []*core.Record{}, err
	}

	// Sort the static records
	sort.Slice(wifirecords, func(i, j int) bool {
		return wifirecords[i].GetDateTime("created").Before(wifirecords[j].GetDateTime("created"))
	})

	// Add the steering records
	wifisteeringrecords, err := generateSsidClientSteeringConfig(app, device)

	if err != nil {
		return []*core.Record{}, err
	}

	// Sort the steering separately
	sort.Slice(wifisteeringrecords, func(i, j int) bool {
		return wifisteeringrecords[i].GetDateTime("created").Before(wifisteeringrecords[j].GetDateTime("created"))
	})

	// Add the dynamic wifi configuration after the static configuration
	return append(wifirecords, wifisteeringrecords...), err
}

func generateUsteerConfig(device *core.Record, app core.App) string {
	wifiApRecords, err := app.FindRecordsByFilter(
		"wifi_aps",
		"device ~ {:device}",
		"", 0, 0,
		dbx.Params{"device": device.Id},
	)
	if err != nil {
		return ""
	}

	wifiIDSet := map[string]struct{}{}
	for _, ap := range wifiApRecords {
		for _, id := range ap.GetStringSlice("wifi") {
			wifiIDSet[id] = struct{}{}
		}
	}
	wifiIDs := make([]string, 0, len(wifiIDSet))
	for id := range wifiIDSet {
		wifiIDs = append(wifiIDs, id)
	}

	wifirecords, err := app.FindRecordsByIds("wifi_ssids", wifiIDs)
	if err != nil {
		return ""
	}
	sort.Slice(wifirecords, func(i, j int) bool {
		return wifirecords[i].GetDateTime("created").Before(wifirecords[j].GetDateTime("created"))
	})

	ssidSet := map[string]struct{}{}
	for _, wifi := range wifirecords {
		if !wifi.GetBool("usteer") {
			continue
		}
		if name := wifi.GetString("ssid"); name != "" {
			ssidSet[name] = struct{}{}
		}
	}

	if len(ssidSet) == 0 {
		return ""
	}

	ssids := make([]string, 0, len(ssidSet))
	for name := range ssidSet {
		ssids = append(ssids, name)
	}
	sort.Strings(ssids)

	output := `
config usteer 'usteer'
        option enabled '1'
        option network 'lan'
        option debug_level '2'
        option ipv6 '0'
        option local_mode '0'
        option syslog '1'
        option roam_trigger '-70'
        option min_signal '-78'
        option roam_delta '10'
        option probe_steering '1'
        option deny_assoc '1'
        option band_steering '1'

`
	for _, name := range ssids {
		output += fmt.Sprintf("        list ssid_list '%s'\n", name)
	}
	return output
}

func generateDeviceConfig(app core.App, record *core.Record) ([]byte, string, error) {
	configfiles := map[string]string{}
	leds := record.GetStringSlice("leds")
	fmt.Println(leds)
	ledrecords, err := app.FindRecordsByIds("leds", leds)
	if err != nil {
		return nil, "", err
	}
	systemconfig := generateHostnameConfig(record)
	systemconfig += generateLedConfigs(ledrecords)
	if len(systemconfig) > 0 {
		configfiles["etc/config/system"] = systemconfig
	}
	numradios := uint(record.GetInt("numradios"))
	fmt.Printf("numradios %d\n", numradios)
	{
		wifirecords, err := generateWifiRecordList(app, record)
		if err != nil {
			return nil, "", err
		}
		// Add the steered Wifi configurations
		//wifisteeringrecords, err := generateSsidClientSteeringConfig(app, record)
		//fmt.Println("SSID STEERING", err)
		//fmt.Println(wifisteeringrecords)
		////if err != nil {
		////	return nil, "", err
		////}
		////wifirecords = append(wifirecords, wifisteeringrecords...)

		//sort.Slice(wifirecords, func(i, j int) bool {
		//	return wifirecords[i].GetDateTime("created").Before(wifirecords[j].GetDateTime("created"))
		//})

		wificonfigstructs := []WifiRecord{}
		for _, wifirecord := range wifirecords {
			wificonfigstruct := WifiRecord{wifirecord}
			wificonfigstructs = append(wificonfigstructs, wificonfigstruct)
		}

		// HostApdPskConfig needs to be called before the generateWifiConfigs
		//wificonfigsstructs /*deviceHasPskConfig*/, _ := generateHostApdPskConfigs(app, wifirecords, &configfiles)
		wificonfigs, has_vlan_config := generateWifiConfigs(wificonfigstructs, numradios, app, record)
		fmt.Println(wificonfigs)
		if len(wificonfigs) > 0 {
			configfiles["etc/config/wireless"] = wificonfigs
		}
		if has_vlan_config {
			configfiles["etc/config/wireless"] += generateHostApdVlanConfig(app)
		}
	}

	{
		radioconfigs := generateRadioConfigs(record, app)
		fmt.Println(radioconfigs)
		if len(radioconfigs) > 0 {
			if existingconfig, ok := configfiles["etc/config/wireless"]; ok {
				configfiles["etc/config/wireless"] = existingconfig + radioconfigs
			} else {
				configfiles["etc/config/wireless"] = radioconfigs
			}
		}
	}
	{
		// Currently the monitoring config is static
		configfiles["etc/config/openwisp-monitoring"] = generateMonitoringConfig()
		configfiles["etc/config/openwisp"] = generateOpenWispConfig()
		configfiles["etc/hotplug.d/openwisp/opensoho"] = dumpRadiosHotplugShim
		configfiles["usr/share/opensoho/dump-radios.uc"] = dumpRadiosScript
		configfiles["usr/share/opensoho/dump-radios-caps.uc"] = dumpRadiosCapsScript
		configfiles["etc/hotplug.d/openwisp/opensoho-poe"] = dumpPoeScript
	}
	{
		sshkeyconfigs := generateSshKeyConfig(app)
		fmt.Println(sshkeyconfigs)
		if len(sshkeyconfigs) > 0 {
			configfiles["etc/dropbear/authorized_keys"] = sshkeyconfigs
		}
	}
	{
		interfacesconfigs := generateInterfacesConfig(app, record)
		fmt.Println(interfacesconfigs)
		if len(interfacesconfigs) > 0 {
			configfiles["etc/config/network"] = interfacesconfigs
		}
	}

	{
		dhcpconfigs := generateDhcpConfig(app, record)
		fmt.Println(dhcpconfigs)
		if len(dhcpconfigs) > 0 {
			configfiles["etc/config/dhcp"] = dhcpconfigs
		}
	}
	{
		usteerconfig := generateUsteerConfig(record, app)
		if len(usteerconfig) > 0 {
			configfiles["etc/config/usteer"] = usteerconfig
		}
	}
	{
		lldpdconfig := generateLldpdConfig(app, record)
		if len(lldpdconfig) > 0 {
			configfiles["etc/config/lldpd"] = lldpdconfig
		}
	}

	if keepList := generateKeepList(configfiles); keepList != "" {
		configfiles["lib/upgrade/keep.d/opensoho"] = keepList
	}

	blob, checksum, err := createConfigTar(configfiles)

	if err != nil {
	}
	return blob, checksum, err
}

// generateKeepList builds the /lib/upgrade/keep.d/opensoho file,
// files under etc/config/ already preserved across sysupgrades
func generateKeepList(configfiles map[string]string) string {
	var paths []string
	for path := range configfiles {
		if strings.HasPrefix(path, "etc/config/") {
			continue
		}
		paths = append(paths, "/"+path)
	}
	sort.Strings(paths)

	output := ""
	for _, path := range paths {
		output += path + "\n"
	}
	return output
}

func findFirstOrNewByFilter(app core.App,
	collection *core.Collection,
	filter string,
	params ...dbx.Params,
) *core.Record {
	record, err := app.FindFirstRecordByFilter(collection, filter, params...)
	if err != nil {
		record = core.NewRecord(collection)
	}
	return record
}

func findFirstOrNew(app core.App, collection *core.Collection, column string, value string) *core.Record {
	record, err := app.FindFirstRecordByData(collection, column, value)
	if err != nil {
		record = core.NewRecord(collection)
	}
	return record
}

func handleBridgeMonitoring(app core.App, iface Interface, device *core.Record, bridgescollection *core.Collection, interfacescollection *core.Collection, ethernetcollection *core.Collection) error {
	record := findFirstOrNewByFilter(app, bridgescollection, "device = {:device} && name = {:name}", dbx.Params{"device": device.Id}, dbx.Params{"name": iface.Name})
	record.Set("name", iface.Name)
	record.Set("device", device.Id)
	if iface.Statistics != nil {
		record.Set("tx_bytes", iface.Statistics.TxBytes)
		record.Set("rx_bytes", iface.Statistics.RxBytes)
	}
	// This is a bit tricky, since we want to split the wired and wireless members
	err := (error)(nil)
	ethernetlist := []string{}
	wifilist := []string{}
	for _, membername := range iface.BridgeMembers {
		if isVlanInterface(membername) {
			// Ours, and riding on an interface the bridge already lists.
			continue
		}
		eth_record, eth_err := app.FindFirstRecordByFilter(ethernetcollection, "device = {:device} && name = {:name}", dbx.Params{"device": device.Id}, dbx.Params{"name": membername})
		wifi_record, wifi_err := app.FindFirstRecordByFilter(interfacescollection, "device = {:device} && interface = {:name}", dbx.Params{"device": device.Id}, dbx.Params{"name": membername})

		if eth_err != nil && !errors.Is(eth_err, sql.ErrNoRows) {
			err = eth_err
			app.Logger().Error("Failed to look up bridge member in the ethernet collection",
				"device", device.Id, "bridge", iface.Name, "member", membername, "error", eth_err)
		}
		if wifi_err != nil && !errors.Is(wifi_err, sql.ErrNoRows) {
			err = wifi_err
			app.Logger().Error("Failed to look up bridge member in the interfaces collection",
				"device", device.Id, "bridge", iface.Name, "member", membername, "error", wifi_err)
		}
		if eth_record != nil && wifi_record != nil {
			err = fmt.Errorf("Ambigious bridge member %s", membername)
			app.Logger().Error("Ambigious bridge member, it is both an ethernet port and a wireless interface",
				"device", device.Id, "bridge", iface.Name, "member", membername)
		}
		if wifi_record == nil && eth_record == nil {
			// Not an error: the member is simply not (yet) known to us, for
			// example a wireless interface whose SSID is unmanaged.
			app.Logger().Warn("Unknown bridge member, it is not registered as an ethernet port or a wireless interface",
				"device", device.Id, "bridge", iface.Name, "member", membername)
		}
		if wifi_record != nil {
			wifilist = append(wifilist, wifi_record.Id)
		}
		if eth_record != nil {
			ethernetlist = append(ethernetlist, eth_record.Id)
		}
	}
	if err != nil {
		// Delete all interface data since it is inconsitent
		ethernetlist = []string{}
		wifilist = []string{}
	}
	record.Set("ethernet", ethernetlist)
	record.Set("wifi", wifilist)
	if saveErr := app.Save(record); saveErr != nil {
		app.Logger().Error("Failed to store bridge", "device", device.Id, "bridge", iface.Name, "error", saveErr)
	}
	return err
}

// bridgeMemberNames collects every interface named as a member of a bridge in
// this payload.
func bridgeMemberNames(interfaces []Interface) map[string]bool {
	members := map[string]bool{}
	for _, iface := range interfaces {
		if iface.Type != "bridge" {
			continue
		}
		for _, membername := range iface.BridgeMembers {
			members[membername] = true
		}
	}
	return members
}

// isWiredPort reports whether an interface should be recorded in the ethernet
// collection. netjson-monitoring can only label a port "ethernet" when the
// driver exposes ethtool link modes; virtio and similar NICs fall back to
// "other". Membership of a bridge is what tells us such an interface is a real
// wired port rather than a tunnel.
func isWiredPort(iface Interface, bridgeMembers map[string]bool) bool {
	switch iface.Type {
	case "ethernet":
		return true
	case "other":
		// Our own VLAN interfaces are bridge members too, but they are not
		// ports.
		return !isVlanInterface(iface.Name) && bridgeMembers[iface.Name]
	}
	return false
}

// pruneEthernetPorts drops the device's ethernet rows that this payload no
// longer reports as wired ports - a renamed port, or a VLAN interface recorded
// before those were filtered out. A payload with no ports at all says nothing,
// so it prunes nothing.
func pruneEthernetPorts(app core.App, device *core.Record, seen map[string]bool) {
	if len(seen) == 0 {
		return
	}
	records, err := app.FindAllRecords("ethernet", dbx.HashExp{"device": device.Id})
	if err != nil {
		app.Logger().Error("Failed to list ethernet ports", "device", device.Id, "error", err)
		return
	}
	for _, record := range records {
		name := record.GetString("name")
		if seen[name] {
			continue
		}
		if err := app.Delete(record); err != nil {
			app.Logger().Error("Failed to delete stale ethernet port",
				"device", device.Id, "port", name, "error", err)
		}
	}
}

func handleEthernetMonitoring(app core.App, iface Interface, device *core.Record, ethernetcollection *core.Collection) {
	record := findFirstOrNewByFilter(app, ethernetcollection, "device = {:device} && name = {:name}", dbx.Params{"device": device.Id}, dbx.Params{"name": iface.Name})
	record.Set("name", iface.Name)
	record.Set("device", device.Id)
	record.Set("speed", iface.Speed)
	if iface.Statistics != nil {
		record.Set("tx_bytes", iface.Statistics.TxBytes)
		record.Set("rx_bytes", iface.Statistics.RxBytes)
	}
	if err := app.Save(record); err != nil {
		app.Logger().Error("Failed to store ethernet port", "device", device.Id, "port", iface.Name, "error", err)
	}
}

func updateInterface(app core.App, iface Interface, deviceId string, interfaceCollection *core.Collection) error {
	band := frequencyToBand(iface.Wireless.Frequency)
	if band == "unknown" { // Todo add another frequencyToBand function that returns an error
		err := fmt.Errorf("Uknown Band %d", iface.Wireless.Frequency)
		app.Logger().Error("Wireless interface reports a frequency outside the known bands",
			"device", deviceId, "interface", iface.Name, "frequency", iface.Wireless.Frequency)
		return err
	}

	// Todo verify that only one record exists
	ifacerecords, err := app.FindRecordsByFilter(
		"interfaces",
		"device = {:device} && interface = {:interface}", "", 0, 0,
		dbx.Params{"device": deviceId, "interface": iface.Name})
	if err != nil {
		app.Logger().Error("Failed to look up wireless interface",
			"device", deviceId, "interface", iface.Name, "error", err)
		return err
	}
	wifirecord, err := getWifiRecord(app, iface.Wireless.SSID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			app.Logger().Warn("Wireless interface broadcasts an SSID that is not managed by OpenSOHO",
				"device", deviceId, "interface", iface.Name, "ssid", iface.Wireless.SSID)
		} else {
			app.Logger().Error("Failed to look up the SSID of a wireless interface",
				"device", deviceId, "interface", iface.Name, "ssid", iface.Wireless.SSID, "error", err)
		}
		return err
	}

	if len(ifacerecords) == 0 {
		fmt.Println("NEW IFACE")
		record := core.NewRecord(interfaceCollection)
		record.Set("device", deviceId)
		record.Set("wifi", wifirecord.Id)
		record.Set("band", band)
		record.Set("mac_address", iface.MAC)
		record.Set("interface", iface.Name)
		if err := app.Save(record); err != nil {
			app.Logger().Error("Failed to store wireless interface",
				"device", deviceId, "interface", iface.Name, "ssid", iface.Wireless.SSID,
				"band", band, "mac", iface.MAC, "error", err)
			return err
		}
	} else {
		record := ifacerecords[0]
		if wifirecord.Id != record.Get("wifi") ||
			band != record.Get("band") ||
			record.Get("mac_address") != iface.MAC {
			record.Set("device", deviceId)
			record.Set("wifi", wifirecord.Id)
			record.Set("band", band)
			record.Set("mac_address", iface.MAC)
			record.Set("interface", iface.Name)
			if err := app.Save(record); err != nil {
				app.Logger().Error("Failed to update wireless interface",
					"device", deviceId, "interface", iface.Name, "ssid", iface.Wireless.SSID,
					"band", band, "mac", iface.MAC, "error", err)
				return err
			}
			fmt.Println(ifacerecords)
		}
	}
	return nil
}

func handleMonitoring(e *core.RequestEvent, app core.App, device *core.Record, collection *core.Collection) (error, radioReport) {
	e.Response.Header().Set("X-Openwisp-Controller", "true")
	agentTime := e.Request.URL.Query().Get("time")
	// The openwisp agent marks the up-to-date info with current=true
	// Only live data is published to Home Assistant does not support backfill over MQTT
	current := e.Request.URL.Query().Get("current") == "true"
	report := radioReport{current: current}
	if e.Request.Header.Get("Content-Length") == "0" {
		app.Logger().Info("Ignored empty monitoring request 1", "userIP", e.RealIP())
		return e.Blob(200, "text/plain", []byte("")), report
	}
	// Both DeviceMonitoring and OpenSoho payloads arrive at this endpoint, so
	// read the body once and dispatch on the "type" discriminator.
	body, err := io.ReadAll(e.Request.Body)
	if err != nil {
		fmt.Println(err)
		return e.BadRequestError("Failed to read body", err), report
	}
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		fmt.Println(err)
		return e.BadRequestError("Failed to parse json", err), report
	}
	switch envelope.Type {
	case "OpenSoho":
		// Radio dump produced by scripts/dump-radios.uc.
		var osd OpenSohoData
		if err := json.Unmarshal(body, &osd); err != nil {
			fmt.Println(err)
			return e.BadRequestError("Failed to parse OpenSoho json", err), report
		}
		handleOpenSohoMonitoring(app, device, osd, current)
		// The dump enumerates every UCI wifi-device, so absence means gone.
		report.radios = radiosFromOpenSoho(app, device, osd)
		report.complete = true
	case "DeviceMonitoring":
		var payload MonitoringData
		if err := json.Unmarshal(body, &payload); err != nil {
			fmt.Println(err)
			return e.BadRequestError("Failed to parse json", err), report
		}
		report.radios = handleDeviceMonitoring(app, device, collection, payload, agentTime, current)
	default:
		errormsg := fmt.Sprintf(`Invalid type '%s' in JSON`, envelope.Type)
		fmt.Println(errormsg)
		return e.BadRequestError(errormsg, ""), report
	}
	return e.Blob(200, "text/plain", []byte("")), report
}

// handleDeviceMonitoring stores a DeviceMonitoring report from the OpenWISP
// agent and returns the radios it mentions. A part of the report that can't be
// stored is logged and skipped, the agent would only resend the same report.
func handleDeviceMonitoring(app core.App, device *core.Record, collection *core.Collection, payload MonitoringData, agentTime string, current bool) map[int]Radio {
	radios := make(map[int]Radio)
	interfacecollection, _ := app.FindCachedCollectionByNameOrId("interfaces")
	wificollection, _ := app.FindCachedCollectionByNameOrId("wifi_ssids")

	ethernetcollection, _ := app.FindCachedCollectionByNameOrId("ethernet")
	bridgescollection, _ := app.FindCachedCollectionByNameOrId("bridges")

	bridgeMembers := bridgeMemberNames(payload.Interfaces)
	wiredPorts := map[string]bool{}

	// Backfilled reports are stored too, they fill the gaps in the history.
	sampleTime, ok := parseAgentTime(agentTime)
	if !ok {
		sampleTime = time.Now().UTC()
	}
	keepClientHistory := historyRetentionDays(app) > 0
	reportedClients := map[string]reportedCounters{}

	for _, iface := range payload.Interfaces {
		if iface.Type == "wireless" && iface.Wireless != nil {
			if interfacecollection != nil && wificollection != nil {
				err := updateInterface(app, iface, device.Id, interfacecollection)
				if err != nil {
					fmt.Println("Failed to add interface")
				}
			}
			radionum, err := extractRadioNumber(iface.Name)
			if err != nil {
				app.Logger().Error("Could not determine the radio for a wireless interface, please report a github issue",
					"device", device.Id, "interface", iface.Name, "error", err)
			} else {
				radios[radionum] = Radio{Frequency: iface.Wireless.Frequency, Channel: iface.Wireless.Channel, HTmode: iface.Wireless.HTmode, TxPower: iface.Wireless.TxPower}
			}

			for _, client := range iface.Wireless.Clients {
				client.MAC = normalizeClientMAC(client.MAC)
				if client.Assoc {
					reportedClients[client.MAC] = reportedCounters{rx: client.Bytes.Rx, tx: client.Bytes.Tx}
					cliententry, err := app.FindFirstRecordByData(collection, "mac_address", client.MAC)
					if err != nil {
						cliententry = core.NewRecord(collection)
					}
					if stations.isStale(device.Id, cliententry.GetString("device"), client, sampleTime) {
						fmt.Printf("Ignored stale client on %s: %s %s\n", iface.Name, client.MAC, device.GetString("id"))
						continue
					}
					fmt.Printf("Associated client on %s: %s %s\n", iface.Name, client.MAC, device.GetString("id"))
					cliententry.Set("mac_address", client.MAC)
					cliententry.Set("vendor", lookupVendor(client.MAC))
					cliententry.Set("connected_to_hostname", iface.Name)
					cliententry.Set("signal", client.Signal)
					cliententry.Set("ssid", iface.Wireless.SSID)
					cliententry.Set("frequency", iface.Wireless.Frequency)
					cliententry.Set("channel", iface.Wireless.Channel)
					cliententry.Set("band", frequencyToBand(iface.Wireless.Frequency))
					cliententry.Set("tx_rate", client.Rate.Tx)
					cliententry.Set("rx_rate", client.Rate.Rx)
					cliententry.Set("tx_bytes", client.Bytes.Tx)
					cliententry.Set("rx_bytes", client.Bytes.Rx)
					cliententry.Set("device", device.GetString("id"))
					if err := app.Save(cliententry); err != nil {
						// Only skip this client: the rest of the report is still valid.
						app.Logger().Error("Failed to store client",
							"device", device.Id, "interface", iface.Name, "mac", client.MAC, "error", err)
						continue
					}
					if keepClientHistory {
						storeClientSample(app, cliententry, device, iface.Wireless.SSID, frequencyToBand(iface.Wireless.Frequency), client, sampleTime)
					}
				}
			}
		}
		if isWiredPort(iface, bridgeMembers) {
			handleEthernetMonitoring(app, iface, device, ethernetcollection)
			wiredPorts[iface.Name] = true
		}
	}

	// Add the bridges after the other interfaces to ensure all new data is available
	for _, iface := range payload.Interfaces {
		if iface.Type == "bridge" {
			handleBridgeMonitoring(app, iface, device, bridgescollection, interfacecollection, ethernetcollection)
		}
	}

	stations.record(device.Id, reportedClients, sampleTime)

	// After the bridges, so their member lists are rebuilt before the rows they
	// referenced go away.
	pruneEthernetPorts(app, device, wiredPorts)

	storeDHCPLeases(app, payload.DHCPLeases, types.NowDateTime())

	storeResourceSample(app, device, payload.Resources, payload.General.Uptime, sampleTime)

	if current {
		storeDeviceHostname(app, device, payload.General.Hostname)
	}

	//current := e.Request.URL.Query().Get("current")
	fmt.Println(payload.Type, "@", agentTime)
	return radios
}

// storeDeviceHostname stores the hostname the device reports as its name.
// Only called for a live report: a replayed one may predate a rename. Until
// the device runs the generated config, its hostname is the one it came with,
// not ours. The config sets the hostname to the normalized name, so a name
// that normalizes to the reported hostname is kept as the user wrote it.
func storeDeviceHostname(app core.App, device *core.Record, hostname string) {
	if hostname == "" || !records.NewDevice(device).IsConfigApplied() ||
		normalizeHostname(device.GetString("name")) == hostname {
		return
	}
	device.Set("name", hostname)
	if err := app.Save(device); err != nil {
		app.Logger().Error("Failed to store device hostname",
			"device", device.Id, "hostname", hostname, "error", err)
	}
}

// storeClientSample appends the byte counters and signal (dBm) of one
// associated client to its history, with the device, SSID and band (GHz) it
// was connected to. The
// counters are cumulative, as reported by the AP: rx is what the AP received
// from the client, tx what it sent to it. They restart when the client
// reconnects.
func storeClientSample(app core.App, clientRecord *core.Record, device *core.Record, ssid string, band string, client Client, sampleTime time.Time) {
	collection, err := app.FindCachedCollectionByNameOrId("client_resources")
	if err != nil {
		return
	}
	record := core.NewRecord(collection)
	record.Set("client", clientRecord.Id)
	record.Set("device", device.Id)
	record.Set("ssid", ssid)
	record.Set("band", band)
	record.Set("signal", client.Signal)
	record.Set("time", sampleTime)
	record.Set("rx_bytes", client.Bytes.Rx)
	record.Set("tx_bytes", client.Bytes.Tx)
	if err := app.Save(record); err != nil {
		app.Logger().Error("Failed to store client sample", "client", clientRecord.Id, "device", device.Id, "error", err)
	}
}

// staleStationWindow is how long the last report of a device counts as
// current when deciding whether another device lists a client stale. Devices
// report about every 15s.
const staleStationWindow = time.Minute

type reportedCounters struct {
	rx, tx uint64
}

type reportedStations struct {
	time    time.Time
	clients map[string]reportedCounters // mac -> byte counters
}

// stationTracker remembers the associated clients of the last monitoring
// report of each device, to recognize stale station entries. An AP only
// notices that a client roamed away when its inactivity timer expires (5
// minutes by default, 802.11r roams don't tell it), and keeps listing the
// client with frozen counters and signal until then. Both APs then report the
// client, and alternating between them shows as roams and traffic peaks.
type stationTracker struct {
	mu      sync.Mutex
	devices map[string]reportedStations // device id -> last report
}

var stations stationTracker

// isStale tells whether the client listed by device is a stale entry: the
// client is attributed to another device (owner) that listed it in its last
// report, while device already listed it in its previous report without the
// counters restarting. A client that is new on device, or whose owner stopped
// listing it or reporting, moves to device. Without a previous report, as
// after a restart or for backfilled reports, nothing is stale.
func (s *stationTracker) isStale(deviceId string, ownerId string, client Client, sampleTime time.Time) bool {
	if ownerId == "" || ownerId == deviceId {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, ok := s.devices[deviceId]
	if !ok || sampleTime.Before(previous.time) {
		return false
	}
	counters, ok := previous.clients[client.MAC]
	if !ok || client.Bytes.Rx < counters.rx || client.Bytes.Tx < counters.tx {
		// (re)associated here
		return false
	}
	owner, ok := s.devices[ownerId]
	if !ok || sampleTime.Sub(owner.time) > staleStationWindow {
		return false
	}
	_, listed := owner.clients[client.MAC]
	return listed
}

// record stores the associated clients of a report of device, unless it is
// older than the last one (backfilled).
func (s *stationTracker) record(deviceId string, clients map[string]reportedCounters, sampleTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.devices == nil {
		s.devices = map[string]reportedStations{}
	}
	if previous, ok := s.devices[deviceId]; ok && sampleTime.Before(previous.time) {
		return
	}
	s.devices[deviceId] = reportedStations{time: sampleTime, clients: clients}
}

// agentTimeLayout is the UTC timestamp the openwisp agent puts in the "time"
// query parameter: the spool file name (date -u +'%d-%m-%Y_%H:%M:%S') with
// ".000000" appended.
const agentTimeLayout = "02-01-2006_15:04:05.000000"

func parseAgentTime(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(agentTimeLayout, value)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// storeResourceSample appends one CPU load/memory/uptime sample to the
// device's resource history. uptime is in seconds.
func storeResourceSample(app core.App, device *core.Record, resources Resources, uptime int, sampleTime time.Time) {
	if len(resources.Load) < 3 && resources.Memory.Total == 0 && uptime <= 0 {
		return
	}
	if historyRetentionDays(app) == 0 {
		return
	}
	collection, err := app.FindCachedCollectionByNameOrId("device_resources")
	if err != nil {
		return
	}
	record := core.NewRecord(collection)
	record.Set("device", device.Id)
	record.Set("time", sampleTime)
	if len(resources.Load) >= 3 {
		record.Set("load1", resources.Load[0])
		record.Set("load5", resources.Load[1])
		record.Set("load15", resources.Load[2])
	}
	record.Set("cpus", resources.Cpus)
	record.Set("mem_total", resources.Memory.Total)
	record.Set("mem_available", resources.Memory.Available)
	record.Set("mem_free", resources.Memory.Free)
	record.Set("mem_cached", resources.Memory.Cached)
	record.Set("mem_buffered", resources.Memory.Buffered)
	record.Set("swap_total", resources.Swap.Total)
	record.Set("swap_free", resources.Swap.Free)
	if uptime > 0 {
		record.Set("uptime", uptime)
	}
	if err := app.Save(record); err != nil {
		app.Logger().Error("Failed to store resource sample", "device", device.Id, "error", err)
	}
}

const (
	defaultHistoryRetentionDays = 0
	maxHistoryRetentionDays     = 365
)

// historyRetentionDays is how long the resource history is kept, from the
// history_retention_days setting. 0 means no history is stored.
func historyRetentionDays(app core.App) int {
	record, err := app.FindFirstRecordByData("settings", "name", "history_retention_days")
	if err != nil {
		return defaultHistoryRetentionDays
	}
	days, err := strconv.Atoi(record.GetString("value"))
	if err != nil || days < 0 || days > maxHistoryRetentionDays {
		return defaultHistoryRetentionDays
	}
	return days
}

// pruneResourceHistory drops the device and client resource samples older
// than the retention.
// A retention of 0 drops all of them.
func pruneResourceHistory(app core.App, now time.Time) {
	days := historyRetentionDays(app)
	var where dbx.Expression
	if days > 0 {
		cutoff, err := types.ParseDateTime(now.AddDate(0, 0, -days))
		if err != nil {
			return
		}
		where = dbx.NewExp("time < {:cutoff}", dbx.Params{"cutoff": cutoff.String()})
	}
	for _, table := range []string{"device_resources", "client_resources"} {
		if _, err := app.DB().Delete(table, where).Execute(); err != nil {
			app.Logger().Error("Failed to prune resource history", "table", table, "error", err)
		}
	}
}

func storeDHCPLeases(app core.App, leaseslist []DHCPLease, expirytime types.DateTime) {
	// TODO needs to run in a transaction?
	collection, _ := app.FindCachedCollectionByNameOrId("dhcp_leases")
	//var leasesmap map[string]DHCPLease
	for _, lease := range leaseslist {
		fmt.Println("DHCPLEASE", lease.MACAddress, lease.ClientID, lease.IPAddress, lease.Hostname, lease.Expiry)
		// An already expired lease would only overwrite the live one another
		// device reported for the same MAC, and be deleted right after. Stale
		// leases files on access points do this every monitoring cycle.
		if int64(lease.Expiry) < expirytime.Time().Unix() {
			continue
		}
		record := findFirstOrNew(app, collection, "mac_address", lease.MACAddress)
		record.Set("mac_address", lease.MACAddress)
		record.Set("ip_address", lease.IPAddress)
		if lease.Hostname != "*" {
			record.Set("hostname", lease.Hostname)
		} else {
			record.Set("hostname", nil)
		}
		record.Set("expiry", lease.Expiry)
		err := app.Save(record)
		if err != nil {
			fmt.Println("Could not store DHCP LEASE", err)
		}
		//leasesmap[lease.MACAddress] = lease
	}

	_, err := app.DB().Delete("dhcp_leases", dbx.NewExp("expiry < {:expiry}", dbx.Params{"expiry": expirytime.String()})).Execute()
	if err != nil {
		fmt.Println("Failed to clean expired DHCP Leases", err)
	}

	//return leasesmap
}

func handleDeviceInfoUpdate(e *core.RequestEvent) error {
	e.Response.Header().Set("X-Openwisp-Controller", "true")
	data := struct {
		// unexported to prevent binding
		somethingPrivate string

		Key    string `form:"key"`
		Model  string `form:"model"`
		Os     string `form:"os"`
		System string `form:"system"`
	}{}
	if err := e.BindBody(&data); err != nil {
		return e.BadRequestError("Missing fields", err)
	}
	record, err := getDeviceRecord(e, data.Key)
	if err != nil {
		fmt.Println(err)
		return e.ForbiddenError("Not allowed", err)
	}
	record.Set("model", data.Model)
	record.Set("os", data.Os)
	record.Set("system", data.System)
	err = e.App.Save(record)
	if err != nil {
		return e.InternalServerError("Info update failed", err)
	}
	response := fmt.Sprintf("update-info: success\n")

	return e.Blob(200, "text/plain", []byte(response))
}

func handleDeviceStatusUpdate(e *core.RequestEvent) error {
	e.Response.Header().Set("X-Openwisp-Controller", "true")
	data := struct {
		// unexported to prevent binding
		somethingPrivate string

		Status      string `form:"status"`
		Key         string `form:"key"`
		ErrorReason string `form:"error_reason"`
	}{}
	if err := e.BindBody(&data); err != nil {
		return e.BadRequestError("Missing fields", err)
	}
	record, err := getDeviceRecord(e, data.Key)
	if err != nil {
		fmt.Println(err)
		return e.ForbiddenError("Not allowed", err)
	}
	record.Set("config_status", data.Status)
	record.Set("error_reason", data.ErrorReason)
	err = e.App.Save(record)
	if err != nil {
		return e.InternalServerError("Status update failed", err)
	}
	response := fmt.Sprintf("report-result: success\ncurrent-status: %s\n", data.Status)

	return e.Blob(200, "text/plain", []byte(response))
}

func handleDeviceRegistration(e *core.RequestEvent, shared_secret string, enableNewDevices bool) error {
	e.Response.Header().Set("X-Openwisp-Controller", "true")
	data := struct {
		// unexported to prevent binding
		somethingPrivate string

		Backend    string `form:"backend"`
		Key        string `form:"key"`
		Secret     string `form:"secret"`
		Name       string `form:"name"`
		HardwareId string `form:"hardware_id"`
		MacAddress string `form:"mac_address"`
		Tags       string `form:"tags"`
		Model      string `form:"model"`
		Os         string `form:"os"`
		System     string `form:"system"`
	}{}
	if err := e.BindBody(&data); err != nil {
		fmt.Println(err)
		return e.BadRequestError("Missing fields", err)
	}
	if data.Secret != shared_secret {
		return e.ForbiddenError("Registration failed!", "unrecognized secret")
	}
	pbID, err := hexToPocketBaseID(data.Key)
	if err != nil {
		return e.BadRequestError("Bad key", err)
	}
	record, err := e.App.FindRecordById("devices", pbID)

	// hexToPocketBaseID only keeps ~77 of the key's 128 bits, so a different
	// key can collide on pbID. Don't hand out an existing device's identity
	// to whoever presents a colliding key - require the full key to match.
	if err == nil && !security.Equal(record.GetString("key"), data.Key) {
		return e.BadRequestError("Registration failed!", "key mismatch")
	}

	isNew := 1
	var device_uuid string = uuid.New().String()

	if err == nil {
		isNew = 0
		fmt.Println("Hello back")
		device_uuid = record.GetString("uuid")
	} else {
		// Register new device
		if data.Backend != "netjsonconfig.OpenWrt" {
			return e.BadRequestError("Registration failed!", "wrong backend")
		}
		fmt.Println("Hello")
		collection, err := e.App.FindCachedCollectionByNameOrId("devices")

		if err != nil {
			return e.BadRequestError("Registration failed!", err)
		}

		record := core.NewRecord(collection)
		record.Set("id", pbID)
		record.Set("backend", data.Backend)
		record.Set("key", data.Key)
		record.Set("name", data.Name)
		record.Set("hardware_id", data.HardwareId)
		record.Set("mac_address", data.MacAddress)
		record.Set("uuid", device_uuid)
		record.Set("model", data.Model)
		record.Set("os", data.Os)
		record.Set("system", data.System)
		record.Set("ip_address", e.RealIP())
		record.Set("health_status", "unknown")
		record.Set("config_status", "applied")
		record.Set("enabled", enableNewDevices)
		err = e.App.Save(record)
		if err != nil {
			return e.BadRequestError("Registration failed!", err)
		}
	}
	response := fmt.Sprintf(`registration-result: %s
uuid: %s
key: %s
hostname: %s
is-new: %d
`, "success", device_uuid, data.Key, data.Name, isNew)

	return e.Blob(201, "text/plain", []byte(response))
}

// keyedMutex serializes work per key (here: per device id). Concurrent
// monitoring posts for the same device queue; different devices run in parallel.
// Use a channel, since Mutexes can't have a timeout
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

// Lock acquires the per-key lock, blocking until it is free or ctx is done.
// Returns an unlock func and true on success; nil and false if ctx expired
// (or the client disconnected) before the lock was acquired.
func (k *keyedMutex) Lock(ctx context.Context, key string) (func(), bool) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]chan struct{}{}
	}
	ch, ok := k.locks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		k.locks[key] = ch
	}
	k.mu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, true
	case <-ctx.Done():
		return nil, false
	}
}

func bindAppHooks(app core.App, shared_secret string, enableNewDevices bool) {
	var deviceLocks keyedMutex
	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		se.Router.POST("/controller/register/", func(e *core.RequestEvent) error {
			return handleDeviceRegistration(e, shared_secret, enableNewDevices)
		})
		se.Router.POST("/controller/report-status/{device_uuid}/", handleDeviceStatusUpdate)
		se.Router.POST("/controller/update-info/{device_uuid}/", handleDeviceInfoUpdate)

		se.Router.GET("/controller/checksum/{device_uuid}/", func(e *core.RequestEvent) error {
			e.Response.Header().Set("X-Openwisp-Controller", "true")
			key := e.Request.URL.Query().Get("key")
			record, err := getDeviceRecord(e, key)
			if err != nil {
				return e.ForbiddenError("Not allowed", err)
			}

			data, checksum, err := generateDeviceConfig(app, record)
			if err != nil {
				return e.InternalServerError("Internal error", err)
			}
			saveDeviceConfig(e.App, record, data, checksum)

			return e.Blob(200, "text/plain", []byte(checksum))
		})

		se.Router.GET("/controller/download-config/{device_uuid}/", func(e *core.RequestEvent) error {
			e.Response.Header().Set("X-Openwisp-Controller", "true")
			key := e.Request.URL.Query().Get("key")
			record, err := getDeviceRecord(e, key)
			if err != nil {
				return e.ForbiddenError("Not allowed", err)
			}

			if record.GetBool("enabled") == false {
				fmt.Println("DISABLED", record.GetString("name"))
				return e.NotFoundError("Disabled", nil)
			}

			fmt.Println("OK", record.GetString("name"), record.GetBool("enabled"))
			response, _, err := generateDeviceConfig(app, record)
			if err != nil {
				return e.InternalServerError("Internal error", err)
			}

			return e.Blob(200, "application/octet-stream", []byte(response))
		})

		// The openwisp-monitoring agent only discards spooled data on HTTP 400;
		// any other non-200 makes it retry and keep the file. Return 400 for
		// errors where retrying can't help, so the spool doesn't fill up.
		se.Router.POST("/api/v1/monitoring/device/", func(e *core.RequestEvent) error {

			key := e.Request.URL.Query().Get("key")
			device, err := getDeviceRecord(e, key)
			if err != nil {
				return e.BadRequestError("Not allowed", err)
			}

			ctx, cancel := context.WithTimeout(e.Request.Context(), 10*time.Second)
			defer cancel()
			unlock, ok := deviceLocks.Lock(ctx, device.Id)
			if !ok {
				e.Response.Header().Set("Retry-After", "10")
				return e.TooManyRequestsError("Device monitoring busy, retry later", nil)
			}
			defer unlock()

			collection, err := app.FindCachedCollectionByNameOrId("clients")
			if err != nil {
				return e.BadRequestError("Could not find collection", err)
			}

			err, report := handleMonitoring(e, app, device, collection)
			updateRadios(device, app, report.radios, report.current, report.complete)
			return err
		})

		// Regenerate all configs to have a correct "modified" flag
		regenerateAllDeviceConfigs(se.App)

		// Connect to the MQTT broker (if configured) so PoE telemetry can be
		// published to Home Assistant. Failures are logged but non-fatal.
		if err := mqtt.Configure(loadMQTTConfig(se.App)); err != nil {
			app.Logger().Warn("MQTT connect failed", "error", err)
		}

		return se.Next()
	})

	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		mqtt.Close()
		return e.Next()
	})

	app.OnRecordCreateExecute("devices").BindFunc(func(e *core.RecordEvent) error {
		if err := updateAndStoreDeviceConfig(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})
}

func saveDeviceConfig(app core.App, record *core.Record, data []byte, checksum string) error {
	changed, err := setDeviceConfig(record, data, checksum)
	if err != nil || !changed {
		return err
	}
	// A new record isn't persisted yet, so app.Save() here would re-enter
	// the create pipeline - including this same hook - and recurse forever
	// (issue #62). Just set the fields; the in-flight create saves them.
	if !record.IsNew() {
		if err := app.Save(record); err != nil {
			return err
		}
	}
	return nil
}

// setDeviceConfig puts a generated config on the record without saving it,
// and marks the config modified. It reports whether the config changed: an
// unchanged checksum leaves the record alone, so config_status stays applied.
func setDeviceConfig(record *core.Record, data []byte, checksum string) (bool, error) {
	if strings.SplitN(record.GetString("config"), "_", 2)[0] == checksum {
		fmt.Println("record config up to date")
		return false, nil
	}
	filename := checksum + ".tar.gz"
	f, err := filesystem.NewFileFromBytes(data, filename)
	if err != nil {
		return false, err
	}
	fmt.Println(filename)
	record.Set("config", f)
	record.Set("config_status", "modified")
	return true, nil
}

// onDeviceUpdateRequest validates a device edited in the UI or the API and
// regenerates its config.
func onDeviceUpdateRequest(e *core.RecordRequestEvent) error {
	if err := validateDevice(e.Record); err != nil {
		return err
	}
	regenerateUpdatedDeviceConfig(e.App, e.Record)
	return e.Next()
}

// regenerateUpdatedDeviceConfig regenerates the config of a device the user
// is updating, so a change that ends up in the config (its name is the
// hostname) marks it modified right away instead of at the device's next
// checksum poll. The fields are set on the record of the update in progress,
// not saved separately. A failure is only logged: the checksum poll retries.
func regenerateUpdatedDeviceConfig(app core.App, record *core.Record) {
	data, checksum, err := generateDeviceConfig(app, record)
	if err == nil {
		_, err = setDeviceConfig(record, data, checksum)
	}
	if err != nil {
		app.Logger().Error("Failed to regenerate device config",
			"device", record.Id, "error", err)
	}
}

func GetDataDirPath() (string, error) {
	if ko_data_path := os.Getenv("KO_DATA_PATH"); ko_data_path == "/var/run/ko" {
		return "/ko-app", nil
	}
	cwdPath, err := os.Getwd()
	if err != nil {
		return cwdPath, err
	}
	return cwdPath, nil
}

func main() {
	shared_secret := os.Getenv("OPENSOHO_SHARED_SECRET")
	if shared_secret == "" {
		fmt.Println("OPENSOHO_SHARED_SECRET environment variable not set!")
		return
	}
	os.Unsetenv("OPENSOHO_SHARED_SECRET")
	var c pocketbase.Config
	cwdPath, err := GetDataDirPath()
	if err != nil {
		fmt.Println("Error:", err)
		return
	}
	c.DefaultDataDir = filepath.Join(cwdPath, "pb_data")

	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: filepath.Join(cwdPath, "pb_data")})

	enableNewDevices := false
	bindAppHooks(app, shared_secret, enableNewDevices)

	// Upstream commands
	// ---------------------------------------------------------------
	// Optional plugin flags:
	// ---------------------------------------------------------------

	var automigrate bool
	app.RootCmd.PersistentFlags().BoolVar(
		&automigrate,
		"automigrate",
		true,
		"enable/disable auto migrations",
	)

	var doFileExtraction bool
	app.RootCmd.PersistentFlags().BoolVar(
		&doFileExtraction,
		"doEmbeddedFileExtraction",
		true,
		"Extracts the embedded migrations and frontend files",
	)

	app.RootCmd.PersistentFlags().BoolVar(
		&enableNewDevices,
		"enableNewDevices",
		true,
		"Enable newly discovered devices, set to false for \"monitoring mode\"",
	)

	var developerMode bool
	app.RootCmd.PersistentFlags().BoolVar(
		&developerMode,
		"developerMode",
		false,
		"Turns off admin protections, only for development",
	)

	app.RootCmd.ParseFlags(os.Args[1:])

	app.OnSettingsListRequest().BindFunc(func(e *core.SettingsListRequestEvent) error {
		e.Settings.Meta.AppName = "OpenSOHO"
		e.Settings.Meta.HideControls = !developerMode

		return e.Next()
	})

	// ---------------------------------------------------------------
	// Plugins and hooks:
	// ---------------------------------------------------------------

	if doFileExtraction {
		if err := copyEmbedDirToDisk(embeddedFiles, cwdPath); err != nil {
			log.Fatal(err)
		}
	}

	// load jsvm (pb_hooks and pb_migrations)
	jsvm.MustRegister(app, jsvm.Config{
		MigrationsDir: filepath.Join(cwdPath, "pb_migrations"),
		HooksDir:      "",
		HooksWatch:    true,
		HooksPoolSize: 15,
	})

	// migrate command (with js templates)
	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		TemplateLang: migratecmd.TemplateLangJS,
		Automigrate:  automigrate,
		Dir:          filepath.Join(cwdPath, "pb_migrations"),
	})

	// GitHub selfupdate
	//ghupdate.MustRegister(app, app.RootCmd, ghupdate.Config{})

	// static route to serves files from the provided public dir
	// (if publicDir exists and the route path is not already defined)
	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
		Func: func(e *core.ServeEvent) error {
			if !e.Router.HasRoute(http.MethodGet, "/{path...}") {
				e.Router.GET("/{path...}", func(e *core.RequestEvent) error {
					e.Response.Header().Set("Content-Type", "text/html; charset=utf-8")
					return e.Redirect(307, "/_/")
				})
			}

			return e.Next()
		},
		Priority: 999, // execute as latest as possible to allow users to provide their own route
	})
	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
		Func: func(e *core.ServeEvent) error {
			// the OpenSOHO customizations of the upstream superuser UI
			e.UIExtensions = append(e.UIExtensions, core.UIExtension{Name: "opensoho", FS: ui.ExtensionFS})

			// the extension files have no hashed names, so don't let the
			// browser keep them for weeks after an upgrade
			e.Router.BindFunc(func(e *core.RequestEvent) error {
				if strings.HasPrefix(e.Request.URL.Path, "/_/extensions") {
					e.Response.Header().Set("Cache-Control", "no-cache")
				}

				return e.Next()
			})

			e.Router.GET("/api/v1/devicestatus/{mac_address}", apiGenerateDeviceStatus).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/frequency-overview", apiFrequencyOverview).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/network-overview", apiNetworkOverview).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/wifi-versions", apiWifiVersions).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/openwrt-versions", apiOpenwrtVersions).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/client-signal-quality", apiClientSignalQuality).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/device-resources/{device}", apiDeviceResources).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/client-resources/{client}", apiClientResources).Bind(apis.RequireAuth())
			e.Router.GET("/api/v1/client-traffic", apiClientTraffic).Bind(apis.RequireAuth())

			return e.Next()
		},
		Priority: 0,
	})

	app.OnRecordUpdateRequest("radios").BindFunc(func(e *core.RecordRequestEvent) error {
		err := validateRadio(e.App, e.Record)
		if err != nil {
			return err
		}

		radio := records.NewRadio(e.Record)
		changed := radio.ConfigChanged() // capture before the save refreshes it

		if err := e.Next(); err != nil {
			return err
		}

		if changed {
			if err := radio.MarkDeviceModified(e.App); err != nil {
				e.App.Logger().Error("Failed to mark device modified", "radio", e.Record.Id, "error", err)
			}
		}
		return nil
	})

	app.OnRecordCreateRequest("devices").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := validateDevice(e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	app.OnRecordUpdateRequest("devices").BindFunc(onDeviceUpdateRequest)

	app.OnRecordDeleteRequest("devices").BindFunc(func(e *core.RecordRequestEvent) error {
		return deviceDeleteError(e.Record.GetString("name"), e.Next())
	})

	app.OnRecordCreateRequest("wifi_ssids").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := validateWifiUsteer(e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	app.OnRecordUpdateRequest("wifi_ssids").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := validateWifiUsteer(e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	app.OnRecordCreateRequest("wifi_aps").BindFunc(validateWifiApsRequest)
	app.OnRecordUpdateRequest("wifi_aps").BindFunc(validateWifiApsRequest)

	// OnRecordValidate (instead of the create/update request hooks) so internal
	// app.Save() calls are covered too. The built-in field validation is bound
	// with priority 99, so this runs first and its message wins over the raw
	// field pattern error.
	app.OnRecordValidate("vlan").BindFunc(func(e *core.RecordEvent) error {
		if err := validateVlan(e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	app.OnRecordValidate("clients").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("mac_address", normalizeClientMAC(e.Record.GetString("mac_address")))
		return e.Next()
	})

	app.OnRecordValidate("dhcp_reservations").BindFunc(func(e *core.RecordEvent) error {
		if err := validateDhcpReservation(e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	app.OnRecordUpdateRequest("settings").BindFunc(func(e *core.RecordRequestEvent) error {
		err := validateSetting(e.Record)
		if err != nil {
			return err
		}
		return e.Next()
	})

	// Reconnect the MQTT publisher whenever an mqtt_* setting changes.
	reconnectMQTT := func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		if strings.HasPrefix(e.Record.GetString("name"), "mqtt_") {
			if err := mqtt.Configure(loadMQTTConfig(e.App)); err != nil {
				e.App.Logger().Warn("MQTT reconnect failed", "error", err)
			}
		}
		return nil
	}
	app.OnRecordAfterUpdateSuccess("settings").BindFunc(reconnectMQTT)
	app.OnRecordAfterCreateSuccess("settings").BindFunc(reconnectMQTT)

	app.Cron().MustAdd("updateDeviceHealth", "* * * * *", func() {
		fmt.Println("Update Device health")
		updateDeviceHealth(app, types.NowDateTime())
	})

	app.Cron().MustAdd("pruneResourceHistory", "17 * * * *", func() {
		pruneResourceHistory(app, time.Now())
	})

	app.Cron().MustAdd("syncOPNsenseLeases", "* * * * *", func() {
		syncOPNsenseLeases(app)
	})

	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

func validateWifiUsteer(record *core.Record) error {
	errs := validation.Errors{}
	if record.GetBool("usteer") {
		if !record.GetBool("ieee80211v_bss_transition") {
			errs["ieee80211v_bss_transition"] = validation.NewError(
				"validation_required_for_usteer",
				"Must be enabled when usteer is enabled.",
			)
		}
		if !record.GetBool("ieee80211k") {
			errs["ieee80211k"] = validation.NewError(
				"validation_required_for_usteer",
				"Must be enabled when usteer is enabled.",
			)
		}
	}
	if len(errs) > 0 {
		return apis.NewBadRequestError("Failed to save record.", errs)
	}
	return nil
}

// validateWifiApsRequest runs all wifi_aps validations, for both the create and
// update request hooks.
func validateWifiApsRequest(e *core.RecordRequestEvent) error {
	if err := validateWifiApsBands(e.Record); err != nil {
		return err
	}
	if err := validateWifiApsMobilityDomain(e.Record); err != nil {
		return err
	}
	if err := validateWifiApsOverlap(e.App, e.Record); err != nil {
		return err
	}
	return e.Next()
}

var mobilityDomainPattern = regexp.MustCompile(`^[0-9a-fA-F]{4}$`)

// validateWifiApsMobilityDomain mirrors the pattern on the mobility_domain
// field. It runs before the built-in field validation, only to replace the raw
// pattern error by a friendlier message.
func validateWifiApsMobilityDomain(record *core.Record) error {
	domain := record.GetString("mobility_domain")
	if domain == "" || mobilityDomainPattern.MatchString(domain) {
		return nil
	}
	return apis.NewBadRequestError("Failed to save record.", validation.Errors{
		"mobility_domain": validation.NewError(
			"validation_invalid_mobility_domain",
			"The mobility domain must be exactly 4 hexadecimal characters (0-9, a-f), e.g. a1b2. Leave it empty to use the OpenWrt default.",
		),
	})
}

func validateWifiApsBands(record *core.Record) error {
	bands := record.GetStringSlice("band")
	// Only validate when 6GHz is selected.
	if !slices.Contains(bands, "6") {
		return nil
	}
	if slices.Contains(bands, "2.4") || slices.Contains(bands, "5") {
		return nil
	}
	errs := validation.Errors{
		"band": validation.NewError(
			"validation_6ghz_requires_lower_band",
			"6 GHz also requires selecting 2.4 GHz or 5 GHz, so clients can discover it via the Reduced Neighbor Report.",
		),
	}
	return apis.NewBadRequestError("Failed to save record.", errs)
}

// validateWifiApsOverlap rejects a wifi_aps record that covers the same device,
// SSID and band as another one when either sets a mobility domain, since it
// would be ambiguous which one applies. Without a mobility domain overlapping
// records are harmless, and separate records per band are always fine.
func validateWifiApsOverlap(app core.App, record *core.Record) error {
	others, err := app.FindAllRecords("wifi_aps")
	if err != nil {
		return err
	}
	for _, other := range others {
		if other.Id == record.Id {
			continue
		}
		if record.GetString("mobility_domain") == "" && other.GetString("mobility_domain") == "" {
			continue
		}
		device := firstCommon(record.GetStringSlice("device"), other.GetStringSlice("device"))
		wifi := firstCommon(record.GetStringSlice("wifi"), other.GetStringSlice("wifi"))
		band := firstCommon(record.GetStringSlice("band"), other.GetStringSlice("band"))
		if device == "" || wifi == "" || band == "" {
			continue
		}

		// Prefer readable names, the ids are only a fallback.
		deviceName, ssid := device, wifi
		if r, err := app.FindRecordById("devices", device); err == nil {
			deviceName = r.GetString("name")
		}
		if r, err := app.FindRecordById("wifi_ssids", wifi); err == nil {
			ssid = r.GetString("ssid")
		}
		return apis.NewBadRequestError("Failed to save record.", validation.Errors{
			"band": validation.NewError(
				"validation_wifi_aps_overlap",
				fmt.Sprintf("SSID %q on device %q is already configured for %s GHz in record %s; records with a mobility domain cannot overlap.", ssid, deviceName, band, other.Id),
			),
		})
	}
	return nil
}

// firstCommon returns the first value of a that is also in b, or "".
func firstCommon(a, b []string) string {
	for _, v := range a {
		if slices.Contains(b, v) {
			return v
		}
	}
	return ""
}

func validateDevice(record *core.Record) error {
	errs := validation.Errors{}
	if !isValidHostname(record.GetString("name")) {
		errs["name"] = validation.NewError("validation_invalid_hostname", "Name cannot be converted into a valid hostname.")
	}
	if len(errs) > 0 {
		return apis.NewBadRequestError("Failed to save record.", errs)
	}
	return nil
}

// validateVlan checks the gateway IP config so an unusable value is rejected on
// save instead of silently degrading the generated config (see
// generateInterfaceVlanConfigInt and generateDhcpConfigForDevice, which only log
// a warning and fall back to 'proto none' / no DHCP block).
// Bound to OnRecordValidate, so it returns validation.Errors directly.
func validateVlan(record *core.Record) error {
	cidr := record.GetString("gateway_ip_config")
	if cidr == "" {
		return nil
	}

	err := validateGatewayIPConfig(cidr)
	if err != nil {
		return validation.Errors{"gateway_ip_config": err}
	}
	return nil
}

func validateGatewayIPConfig(cidr string) error {
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return validation.NewError(
			"validation_invalid_gateway_ip_config",
			"Set a valid gateway IP config e.g. '192.168.1.1/24'.",
		)
	}

	ip4 := ip.To4()
	if ip4 == nil {
		return validation.NewError(
			"validation_invalid_gateway_ip_config",
			"Set a valid IPv4 gateway IP config e.g. '192.168.1.1/24'.",
		)
	}

	// The network and broadcast addresses are not usable as a gateway address.
	// They don't exist for /31 and /32, so skip the check there.
	prefixsize, _ := ipNet.Mask.Size()
	if prefixsize < 31 && (ip4.Equal(ipNet.IP) || ip4.Equal(broadcastAddress(ipNet))) {
		return validation.NewError(
			"validation_invalid_gateway_ip_config",
			"Gateway IP cannot be the network or broadcast address of its subnet.",
		)
	}

	return nil
}

func validateDhcpReservation(record *core.Record) error {
	errs := validation.Errors{}

	hostname, err := normalizeDhcpReservationHostname(record.GetString("hostname"))
	if err != nil {
		errs["hostname"] = validation.NewError("validation_invalid_hostname", "Set a valid hostname containing only letters, digits, and hyphens.")
	} else {
		record.Set("hostname", hostname)
	}

	mac, err := normalizeDhcpReservationMAC(record.GetString("mac_address"))
	if err != nil {
		errs["mac_address"] = validation.NewError("validation_invalid_mac", "Set a valid unicast MAC address, e.g. AA:BB:CC:DD:EE:FF.")
	} else {
		record.Set("mac_address", mac)
	}

	// the IP address is optional
	if value := record.GetString("ip_address"); value != "" {
		if ip, err := normalizeDhcpReservationIP(value); err != nil {
			errs["ip_address"] = validation.NewError("validation_invalid_ipv4", "Set a usable IPv4 host address, e.g. 192.168.1.10.")
		} else {
			record.Set("ip_address", ip)
		}
	}

	if len(errs) > 0 {
		return errs
	}
	return nil
}

func broadcastAddress(ipNet *net.IPNet) net.IP {
	ip := ipNet.IP.To4()
	if ip == nil {
		return nil
	}
	broadcast := make(net.IP, net.IPv4len)
	for i := range ip {
		broadcast[i] = ip[i] | ^ipNet.Mask[i]
	}
	return broadcast
}

func validateSetting(record *core.Record) error {
	name := record.GetString("name")
	value := record.GetString("value")

	errs := validation.Errors{}
	switch name {
	case "country":
		if IsValidCountryCode(value) == false {
			errs["value"] = validation.NewError("validation_invalid_value", "Value must be a 2 letter country code (e.g. 'BE'). '00' for global. Leave empty for the driver default.")
		}
	case "mqtt_enabled":
		if value != "" && value != "true" && value != "false" {
			errs["value"] = validation.NewError("validation_invalid_value", "Value must be 'true' or 'false'.")
		}
	case "mqtt_broker":
		if value != "" && !strings.HasPrefix(value, "tcp://") && !strings.HasPrefix(value, "ssl://") && !strings.HasPrefix(value, "ws://") && !strings.HasPrefix(value, "wss://") {
			errs["value"] = validation.NewError("validation_invalid_value", "Must be a broker URL, e.g. 'tcp://host:1883', 'ssl://host:8883', 'ws://host:8083' or 'wss://host:8084'.")
		}
	case "history_retention_days":
		if value != "" {
			if days, err := strconv.Atoi(value); err != nil || days < 0 || days > maxHistoryRetentionDays {
				errs["value"] = validation.NewError("validation_invalid_value", fmt.Sprintf("Value must be a number of days between 0 and %d. Empty or 0 stores no history.", maxHistoryRetentionDays))
			}
		}
	case "opnsense_enabled", "opnsense_verify_tls":
		if value != "" && value != "true" && value != "false" {
			errs["value"] = validation.NewError("validation_invalid_value", "Value must be 'true' or 'false'.")
		}
	case "opnsense_url":
		if value != "" && opnsense.ValidateURL(value) != nil {
			errs["value"] = validation.NewError("validation_invalid_value", "Must be the OPNsense base URL, e.g. 'https://192.168.1.1'.")
		}
	case "opnsense_api_key", "opnsense_api_secret":
		if value != "" && opnsense.ValidateCredential(value) != nil {
			errs["value"] = validation.NewError("validation_invalid_value", "Must not contain whitespace or control characters.")
		}
	}
	if len(errs) > 0 {
		return apis.NewBadRequestError("Failed to create record.", errs)
	}
	return nil
}

// loadMQTTConfig reads the mqtt_* rows from the settings collection into an
// mqtt.Config. Missing rows leave their fields empty/disabled.
func loadMQTTConfig(app core.App) mqtt.Config {
	cfg := mqtt.Config{}
	records, err := app.FindAllRecords("settings")
	if err != nil {
		app.Logger().Warn("Failed to load MQTT settings", "error", err)
		return cfg
	}
	for _, rec := range records {
		value := rec.GetString("value")
		switch rec.GetString("name") {
		case "mqtt_enabled":
			cfg.Enabled = value == "true"
		case "mqtt_broker":
			cfg.Broker = value
		case "mqtt_username":
			cfg.Username = value
		case "mqtt_password":
			cfg.Password = value
		}
	}
	return cfg
}

func updateAndStoreDeviceConfig(app core.App, record *core.Record) error {
	data, checksum, err := generateDeviceConfig(app, record)
	if err != nil {
		return err
	}
	saveDeviceConfig(app, record, data, checksum)
	return nil
}

func regenerateAllDeviceConfigs(app core.App) {
	records, err := app.FindAllRecords("devices")
	if err != nil {
		fmt.Println("regenerateAllDeviceConfigs: failed to fetch devices", err)
		return
	}
	for _, record := range records {
		if err := updateAndStoreDeviceConfig(app, record); err != nil {
			fmt.Println("regenerateAllDeviceConfigs: failed for", record.GetString("name"), err)
		}
	}
}

// resourceHistoryPoints is roughly how many points the resource history API
// returns when no bucket size is requested.
const resourceHistoryPoints = 300

// ResourceHistoryPoint aggregates the resource samples of one time bucket.
type ResourceHistoryPoint struct {
	Time         int64   `db:"t" json:"t"`
	Load1        float64 `db:"load1" json:"load1"`
	Load5        float64 `db:"load5" json:"load5"`
	Load15       float64 `db:"load15" json:"load15"`
	Load1Max     float64 `db:"load1_max" json:"load1_max"`
	Cpus         int     `db:"cpus" json:"cpus"`
	MemTotal     float64 `db:"mem_total" json:"mem_total"`
	MemAvailable float64 `db:"mem_available" json:"mem_available"`
	MemFree      float64 `db:"mem_free" json:"mem_free"`
	MemCached    float64 `db:"mem_cached" json:"mem_cached"`
	MemBuffered  float64 `db:"mem_buffered" json:"mem_buffered"`
	MemUsed      float64 `db:"mem_used" json:"mem_used"`
	SwapTotal    float64 `db:"swap_total" json:"swap_total"`
	SwapFree     float64 `db:"swap_free" json:"swap_free"`
	SwapUsed     float64 `db:"swap_used" json:"swap_used"`
	Uptime       int64   `db:"uptime" json:"uptime"`
}

// parseUnixParam reads an optional query parameter holding unix seconds.
func parseUnixParam(e *core.RequestEvent, name string, fallback time.Time) (time.Time, error) {
	value := e.Request.URL.Query().Get(name)
	if value == "" {
		return fallback, nil
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(seconds, 0).UTC(), nil
}

// apiDeviceResources returns a device's CPU load and memory history, averaged
// per bucket. "from" and "to" are unix seconds (default: the last 24 hours),
// "bucket" is the bucket size in seconds (default: about 300 points).
// historyRange is the period and bucket size of a history request.
type historyRange struct {
	from, to     time.Time
	fromDT, toDT types.DateTime
	bucket       int64 // seconds
}

// parseHistoryRange reads the "from" and "to" (unix seconds, default: the
// last 24 hours) and "bucket" (seconds, default: about 300 points) query
// parameters of a history request.
func parseHistoryRange(e *core.RequestEvent) (historyRange, error) {
	r := historyRange{}
	var err error
	r.to, err = parseUnixParam(e, "to", time.Now().UTC())
	if err != nil {
		return r, e.BadRequestError("Invalid 'to'", err)
	}
	r.from, err = parseUnixParam(e, "from", r.to.Add(-24*time.Hour))
	if err != nil {
		return r, e.BadRequestError("Invalid 'from'", err)
	}
	if !r.from.Before(r.to) {
		return r, e.BadRequestError("'from' must be before 'to'", nil)
	}

	span := int64(r.to.Sub(r.from).Seconds())
	r.bucket = (span + resourceHistoryPoints - 1) / resourceHistoryPoints
	if value := e.Request.URL.Query().Get("bucket"); value != "" {
		r.bucket, err = strconv.ParseInt(value, 10, 64)
		if err != nil || r.bucket < 1 {
			return r, e.BadRequestError("Invalid 'bucket'", err)
		}
	}
	// The agent reports every 30 seconds, smaller buckets are mostly empty.
	r.bucket = max(r.bucket, 30)

	r.fromDT, err = types.ParseDateTime(r.from)
	if err != nil {
		return r, e.BadRequestError("Invalid 'from'", err)
	}
	r.toDT, err = types.ParseDateTime(r.to)
	if err != nil {
		return r, e.BadRequestError("Invalid 'to'", err)
	}
	return r, nil
}

func apiDeviceResources(e *core.RequestEvent) error {
	device, err := e.App.FindRecordById("devices", e.Request.PathValue("device"))
	if err != nil {
		return e.NotFoundError("Device not found", err)
	}

	r, err := parseHistoryRange(e)
	if err != nil {
		return err
	}
	from, to, bucket, fromDT, toDT := r.from, r.to, r.bucket, r.fromDT, r.toDT

	points := []ResourceHistoryPoint{}
	err = e.App.DB().NewQuery(`
		SELECT
			(CAST(strftime('%s', [[time]]) AS INTEGER) / {:bucket}) * {:bucket} AS t,
			AVG([[load1]]) AS load1,
			AVG([[load5]]) AS load5,
			AVG([[load15]]) AS load15,
			MAX([[load1]]) AS load1_max,
			MAX([[cpus]]) AS cpus,
			AVG([[mem_total]]) AS mem_total,
			AVG([[mem_available]]) AS mem_available,
			AVG([[mem_free]]) AS mem_free,
			AVG([[mem_cached]]) AS mem_cached,
			AVG([[mem_buffered]]) AS mem_buffered,
			AVG([[mem_total]] - [[mem_available]]) AS mem_used,
			AVG([[swap_total]]) AS swap_total,
			AVG([[swap_free]]) AS swap_free,
			AVG([[swap_total]] - [[swap_free]]) AS swap_used,
			MAX([[uptime]]) AS uptime
		FROM {{device_resources}}
		WHERE [[device]] = {:device} AND [[time]] >= {:from} AND [[time]] < {:to}
		GROUP BY t
		ORDER BY t`).Bind(dbx.Params{
		"bucket": bucket,
		"device": device.Id,
		"from":   fromDT.String(),
		"to":     toDT.String(),
	}).All(&points)
	if err != nil {
		return e.InternalServerError("Failed to load resource history", err)
	}

	events, err := deviceRebootEvents(e.App, device.Id, from, to)
	if err != nil {
		return e.InternalServerError("Failed to load resource events", err)
	}

	return e.JSON(http.StatusOK, map[string]any{
		"device": device.Id,
		"from":   from.Unix(),
		"to":     to.Unix(),
		"bucket": bucket,
		"points": points,
		"events": events,
	})
}

// ResourceEvent is something that happened to a device, derived from its
// resource history when it is requested.
type ResourceEvent struct {
	Type       string `json:"type"` // "reboot", "roam", "ssid", "band", "reconnect" or "disconnect"
	Time       int64  `json:"t"`    // unix seconds
	Device     string `json:"device,omitempty"`
	DeviceName string `json:"device_name,omitempty"`
	SSID       string `json:"ssid,omitempty"`
	Band       string `json:"band,omitempty"` // GHz
}

// deviceRebootEvents finds the reboots of a device in [from, to). A sample
// follows a reboot when its uptime is lower than the one of the sample before
// it, or when it booted (its time minus its uptime) after the sample before
// it was taken; the latter finds reboots during a long gap in the reports,
// when the new uptime can exceed the old one. Samples without an uptime (0)
// are skipped.
func deviceRebootEvents(app core.App, deviceId string, from time.Time, to time.Time) ([]ResourceEvent, error) {
	fromDT, err := types.ParseDateTime(from)
	if err != nil {
		return nil, err
	}
	toDT, err := types.ParseDateTime(to)
	if err != nil {
		return nil, err
	}

	var rows []struct {
		Time       int64 `db:"t"`
		Uptime     int64 `db:"uptime"`
		PrevTime   int64 `db:"prev_t"`
		PrevUptime int64 `db:"prev_uptime"`
	}
	// The last sample before the period is included, so a reboot right after
	// the start is found too.
	err = app.DB().NewQuery(`
		SELECT t, uptime, prev_t, prev_uptime FROM (
			SELECT
				CAST(strftime('%s', [[time]]) AS INTEGER) AS t,
				[[uptime]] AS uptime,
				LAG(CAST(strftime('%s', [[time]]) AS INTEGER)) OVER (ORDER BY [[time]]) AS prev_t,
				LAG([[uptime]]) OVER (ORDER BY [[time]]) AS prev_uptime
			FROM {{device_resources}}
			WHERE [[device]] = {:device} AND [[uptime]] > 0 AND [[time]] < {:to} AND [[time]] >= COALESCE(
				(SELECT MAX([[time]]) FROM {{device_resources}}
				WHERE [[device]] = {:device} AND [[uptime]] > 0 AND [[time]] < {:from}),
				{:from})
		)
		WHERE prev_uptime IS NOT NULL AND (uptime < prev_uptime OR t - uptime > prev_t)
		ORDER BY t`).Bind(dbx.Params{
		"device": deviceId,
		"from":   fromDT.String(),
		"to":     toDT.String(),
	}).All(&rows)
	if err != nil {
		return nil, err
	}

	events := []ResourceEvent{}
	for _, r := range rows {
		// The clock of a device without an RTC can be off right after a
		// boot, so keep the boot time between the two samples.
		boot := min(max(r.Time-r.Uptime, r.PrevTime+1), r.Time)
		if boot >= from.Unix() && boot < to.Unix() {
			events = append(events, ResourceEvent{Type: "reboot", Time: boot})
		}
	}
	return events, nil
}

// clientTrafficSQL selects the client samples of the period with the traffic
// since the client's previous sample. The byte counters restart when the
// client reconnects, roams to another AP or switches SSID or band; the traffic
// is then the new counter value. download is what the AP sent to the client (tx),
// upload what it received from it (rx). The %s is the client filter.
//
// The samples from {:start} on are read, so the first sample of the period
// has the one before it.
const clientTrafficSQL = `
	WITH samples AS (
		SELECT
			[[client]] AS client,
			[[device]] AS device,
			[[ssid]] AS ssid,
			[[band]] AS band,
			[[signal]] AS signal,
			CAST(strftime('%%s', [[time]]) AS INTEGER) AS t,
			[[rx_bytes]] AS rx,
			[[tx_bytes]] AS tx,
			LAG(CAST(strftime('%%s', [[time]]) AS INTEGER)) OVER w AS prev_t,
			LAG([[rx_bytes]]) OVER w AS prev_rx,
			LAG([[tx_bytes]]) OVER w AS prev_tx,
			LAG([[device]]) OVER w AS prev_device,
			LAG([[ssid]]) OVER w AS prev_ssid,
			LAG([[band]]) OVER w AS prev_band
		FROM {{client_resources}}
		WHERE %s AND [[time]] < {:to} AND [[time]] >= {:start}
		WINDOW w AS (PARTITION BY [[client]] ORDER BY [[time]])
	),
	deltas AS (
		SELECT *, (
			device != prev_device OR ssid != prev_ssid OR rx < prev_rx OR tx < prev_tx
			-- samples stored before the band was have none
			OR (band != prev_band AND band != '' AND prev_band != '')
		) AS restarted
		FROM samples
		WHERE prev_t IS NOT NULL AND t > prev_t AND t >= {:from}
	),
	traffic AS (
		SELECT *,
			CASE WHEN restarted THEN tx ELSE tx - prev_tx END AS download_bytes,
			CASE WHEN restarted THEN rx ELSE rx - prev_rx END AS upload_bytes
		FROM deltas
	)`

// ClientTrafficPoint is the average traffic of a client in one time bucket,
// in bytes per second while it was connected, and its average signal (dBm).
// The signal is null when it is unknown: samples stored before the signal
// was have 0.
type ClientTrafficPoint struct {
	Time     int64    `db:"bucket_t" json:"t"`
	Download float64  `db:"download" json:"download"`
	Upload   float64  `db:"upload" json:"upload"`
	Signal   *float64 `db:"signal" json:"signal"`
}

// clientsCollection is the collection the client history refers to.
func clientsCollection(app core.App) (*core.Collection, error) {
	resources, err := app.FindCachedCollectionByNameOrId("client_resources")
	if err != nil {
		return nil, err
	}
	field, ok := resources.Fields.GetByName("client").(*core.RelationField)
	if !ok {
		return nil, errors.New("client_resources has no client relation")
	}
	return app.FindCachedCollectionByNameOrId(field.CollectionId)
}

// clientName is the alias of the client, or else its DHCP hostname, or else
// its MAC address.
func clientName(client *core.Record, hostname string) string {
	if alias := client.GetString("alias"); alias != "" {
		return alias
	}
	if hostname != "" {
		return hostname
	}
	return client.GetString("mac_address")
}

// leaseHostnames maps the MAC addresses to the hostnames of their DHCP leases.
// Clients have no lease when it expired or when their DHCP server is not
// monitored, so a failure only leaves out the hostnames.
func leaseHostnames(app core.App, macs []string) map[string]string {
	hostnames := map[string]string{}
	values := make([]any, len(macs))
	for i, mac := range macs {
		values[i] = mac
	}
	records, err := app.FindAllRecords("dhcp_leases", dbx.In("mac_address", values...))
	if err != nil {
		return hostnames
	}
	for _, r := range records {
		hostnames[r.GetString("mac_address")] = r.GetString("hostname")
	}
	return hostnames
}

func deviceNames(app core.App, ids []string) map[string]string {
	names := map[string]string{}
	records, err := app.FindRecordsByIds("devices", ids)
	if err != nil {
		return names
	}
	for _, r := range records {
		names[r.Id] = r.GetString("name")
	}
	return names
}

// clientDisconnectEvents finds when the client disconnected in the period:
// the AP it was last seen on reported twice without it, before it showed up
// again anywhere. Every report of an AP lists all its associated clients, so
// a report without the client means it was gone. One report is not enough:
// APs report out of step, so a roaming client can miss one report of its old
// AP before the new AP reports it. While the AP itself did not report, it is
// unknown whether the client was connected, so that is no disconnect.
//
// The event is at the first report without the client. start is where the
// client samples are read from (see clientTrafficSQL).
func clientDisconnectEvents(app core.App, clientId string, start string, r historyRange) ([]ResourceEvent, error) {
	var rows []struct {
		Time   int64  `db:"t"`
		Device string `db:"device"`
		SSID   string `db:"ssid"`
		Band   string `db:"band"`
	}
	err := app.DB().NewQuery(`
		WITH samples AS (
			SELECT [[device]] AS device, [[ssid]] AS ssid, [[band]] AS band, [[time]] AS time,
				LEAD([[time]]) OVER (ORDER BY [[time]]) AS next_time
			FROM {{client_resources}}
			WHERE [[client]] = {:client} AND [[time]] >= {:start} AND [[time]] < {:to}
		)
		SELECT
			CAST(strftime('%s', MIN(reports.[[time]])) AS INTEGER) AS t,
			samples.device AS device, samples.ssid AS ssid, samples.band AS band
		FROM samples
		JOIN {{device_resources}} reports
			ON reports.[[device]] = samples.device
			AND reports.[[time]] > samples.time
			AND reports.[[time]] < COALESCE(samples.next_time, {:to})
		GROUP BY samples.time
		HAVING COUNT(*) >= 2
		ORDER BY t`).Bind(dbx.Params{
		"client": clientId,
		"start":  start,
		"to":     r.toDT.String(),
	}).All(&rows)
	if err != nil {
		return nil, err
	}

	events := []ResourceEvent{}
	for _, row := range rows {
		if row.Time >= r.from.Unix() {
			events = append(events, ResourceEvent{Type: "disconnect", Time: row.Time, Device: row.Device, SSID: row.SSID, Band: row.Band})
		}
	}
	return events, nil
}

// apiClientResources returns the traffic of one client per bucket, and its
// events: roaming to another AP, switching SSID or band, reconnecting,
// disconnecting and the reboots of the AP it was connected to. See
// parseHistoryRange for the parameters.
func apiClientResources(e *core.RequestEvent) error {
	collection, err := clientsCollection(e.App)
	if err != nil {
		return e.InternalServerError("Failed to find the clients", err)
	}
	client, err := e.App.FindRecordById(collection, e.Request.PathValue("client"))
	if err != nil {
		return e.NotFoundError("Client not found", err)
	}
	r, err := parseHistoryRange(e)
	if err != nil {
		return err
	}

	// the sample right before the period, so its first sample has traffic
	start := r.fromDT.String()
	var before struct {
		Time string `db:"time"`
	}
	err = e.App.DB().NewQuery("SELECT MAX([[time]]) AS time FROM {{client_resources}} WHERE [[client]] = {:client} AND [[time]] < {:from}").
		Bind(dbx.Params{"client": client.Id, "from": r.fromDT.String()}).One(&before)
	if err == nil && before.Time != "" {
		start = before.Time
	}
	params := dbx.Params{
		"client": client.Id,
		"start":  start,
		"from":   r.from.Unix(),
		"to":     r.toDT.String(),
		"bucket": r.bucket,
	}
	query := fmt.Sprintf(clientTrafficSQL, "[[client]] = {:client}")

	points := []ClientTrafficPoint{}
	err = e.App.DB().NewQuery(query + `
		SELECT
			(t / {:bucket}) * {:bucket} AS bucket_t,
			AVG(download_bytes * 1.0 / (t - prev_t)) AS download,
			AVG(upload_bytes * 1.0 / (t - prev_t)) AS upload,
			AVG(NULLIF(signal, 0)) AS signal
		FROM traffic
		GROUP BY bucket_t
		ORDER BY bucket_t`).Bind(params).All(&points)
	if err != nil {
		return e.InternalServerError("Failed to load client history", err)
	}

	var changes []struct {
		Time       int64  `db:"t"`
		Device     string `db:"device"`
		SSID       string `db:"ssid"`
		Band       string `db:"band"`
		PrevDevice string `db:"prev_device"`
		PrevSSID   string `db:"prev_ssid"`
		PrevBand   string `db:"prev_band"`
	}
	err = e.App.DB().NewQuery(query + `
		SELECT t, device, ssid, band, prev_device, prev_ssid, prev_band FROM deltas WHERE restarted ORDER BY t`).Bind(params).All(&changes)
	if err != nil {
		return e.InternalServerError("Failed to load client events", err)
	}

	// where the client was when
	var presence []struct {
		Time   int64  `db:"t"`
		Device string `db:"device"`
	}
	err = e.App.DB().NewQuery(query + `
		SELECT t, device FROM samples ORDER BY t`).Bind(params).All(&presence)
	if err != nil {
		return e.InternalServerError("Failed to load client events", err)
	}
	ids := []string{}
	for _, p := range presence {
		if !slices.Contains(ids, p.Device) {
			ids = append(ids, p.Device)
		}
	}
	names := deviceNames(e.App, ids)

	disconnects, err := clientDisconnectEvents(e.App, client.Id, start, r)
	if err != nil {
		return e.InternalServerError("Failed to load client events", err)
	}
	// connectedTo tells whether the client was on the device at time t: its
	// last sample before t was, and it did not disconnect since.
	connectedTo := func(device string, t int64) bool {
		i := sort.Search(len(presence), func(i int) bool { return presence[i].Time > t })
		if i == 0 || presence[i-1].Device != device {
			return false
		}
		for _, d := range disconnects {
			if d.Time > presence[i-1].Time && d.Time <= t {
				return false
			}
		}
		return true
	}

	events := []ResourceEvent{}
	for _, d := range disconnects {
		d.DeviceName = names[d.Device]
		events = append(events, d)
	}
	for _, c := range changes {
		event := ResourceEvent{Type: "reconnect", Time: c.Time, Device: c.Device, DeviceName: names[c.Device], SSID: c.SSID, Band: c.Band}
		if c.Device != c.PrevDevice {
			event.Type = "roam"
		} else if c.SSID != c.PrevSSID {
			event.Type = "ssid"
		} else if c.Band != c.PrevBand && c.Band != "" && c.PrevBand != "" {
			event.Type = "band"
		}
		events = append(events, event)
	}
	for _, id := range ids {
		reboots, err := deviceRebootEvents(e.App, id, r.from, r.to)
		if err != nil {
			return e.InternalServerError("Failed to load client events", err)
		}
		for _, reboot := range reboots {
			if !connectedTo(id, reboot.Time) {
				continue
			}
			reboot.Device = id
			reboot.DeviceName = names[id]
			events = append(events, reboot)
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Time < events[j].Time })

	return e.JSON(http.StatusOK, map[string]any{
		"client": client.Id,
		"from":   r.from.Unix(),
		"to":     r.to.Unix(),
		"bucket": r.bucket,
		"points": points,
		"events": events,
	})
}

// ClientTraffic is the total traffic of a client in a period, in bytes, and
// the AP and band (GHz) of its last sample in the period.
type ClientTraffic struct {
	Id         string `json:"id"`
	Name       string `json:"name"`
	MAC        string `json:"mac"`
	Device     string `json:"device"`
	DeviceName string `json:"device_name"`
	Band       string `json:"band"`
	Download   int64  `json:"download"`
	Upload     int64  `json:"upload"`
}

// apiClientTraffic lists the clients with history in the period ("from" and
// "to", see parseHistoryRange), by name, with their total traffic and the AP
// and band they were last on.
func apiClientTraffic(e *core.RequestEvent) error {
	collection, err := clientsCollection(e.App)
	if err != nil {
		return e.InternalServerError("Failed to find the clients", err)
	}
	r, err := parseHistoryRange(e)
	if err != nil {
		return err
	}

	var totals []struct {
		Client   string `db:"client"`
		Device   string `db:"device"`
		Band     string `db:"band"`
		Download int64  `db:"download"`
		Upload   int64  `db:"upload"`
	}
	// The samples of the 10 minutes before the period give the first samples
	// of the period their traffic.
	start, err := types.ParseDateTime(r.from.Add(-10 * time.Minute))
	if err != nil {
		return e.BadRequestError("Invalid 'from'", err)
	}
	err = e.App.DB().NewQuery(fmt.Sprintf(clientTrafficSQL, "1 = 1") + `
		SELECT
			c.client AS client,
			(SELECT device FROM samples last WHERE last.client = c.client ORDER BY last.t DESC LIMIT 1) AS device,
			(SELECT band FROM samples last WHERE last.client = c.client ORDER BY last.t DESC LIMIT 1) AS band,
			COALESCE(SUM(traffic.download_bytes), 0) AS download,
			COALESCE(SUM(traffic.upload_bytes), 0) AS upload
		FROM (SELECT DISTINCT client FROM samples WHERE t >= {:from}) c
		LEFT JOIN traffic ON traffic.client = c.client
		GROUP BY c.client`).Bind(dbx.Params{
		"start": start.String(),
		"from":  r.from.Unix(),
		"to":    r.toDT.String(),
	}).All(&totals)
	if err != nil {
		return e.InternalServerError("Failed to load client traffic", err)
	}

	ids := []string{}
	deviceIds := []string{}
	for _, t := range totals {
		ids = append(ids, t.Client)
		if !slices.Contains(deviceIds, t.Device) {
			deviceIds = append(deviceIds, t.Device)
		}
	}
	names := deviceNames(e.App, deviceIds)
	records, err := e.App.FindRecordsByIds(collection, ids)
	if err != nil {
		return e.InternalServerError("Failed to load the clients", err)
	}
	byId := map[string]*core.Record{}
	macs := []string{}
	for _, record := range records {
		byId[record.Id] = record
		macs = append(macs, record.GetString("mac_address"))
	}
	hostnames := leaseHostnames(e.App, macs)

	clients := []ClientTraffic{}
	for _, t := range totals {
		record, ok := byId[t.Client]
		if !ok {
			continue
		}
		mac := record.GetString("mac_address")
		clients = append(clients, ClientTraffic{
			Id:         record.Id,
			Name:       clientName(record, hostnames[mac]),
			MAC:        mac,
			Device:     t.Device,
			DeviceName: names[t.Device],
			Band:       t.Band,
			Download:   t.Download,
			Upload:     t.Upload,
		})
	}
	sort.Slice(clients, func(i, j int) bool {
		return strings.ToLower(clients[i].Name) < strings.ToLower(clients[j].Name)
	})

	return e.JSON(http.StatusOK, map[string]any{
		"from":    r.from.Unix(),
		"to":      r.to.Unix(),
		"clients": clients,
	})
}

func apiGenerateDeviceStatus(e *core.RequestEvent) error {
	mac_address := strings.ToUpper(e.Request.PathValue("mac_address"))
	record, err := e.App.FindFirstRecordByData("devices", "mac_address", mac_address)
	if err != nil {
		fmt.Println("HASS health status NOT FOUND", mac_address)
		return e.NotFoundError("Device not found", err)
	}
	health_status := record.GetString("health_status")
	sensor_status := "off"
	if health_status == "healthy" {
		sensor_status = "on"
	}
	fmt.Println("HASS health status", mac_address, health_status, sensor_status)

	return e.String(200, sensor_status)
}

// apiFrequencyOverview builds the dashboard's per-band channel-bonding overview.
// The scope query param selects which devices are aggregated:
//
//	"healthy" (default) -> only devices with health_status == "healthy"
//	"all"               -> every device
//	<device id>         -> that single device
func apiFrequencyOverview(e *core.RequestEvent) error {
	scope := e.Request.URL.Query().Get("scope")
	if scope == "" {
		scope = "healthy"
	}

	deviceRecords, err := e.App.FindAllRecords("devices")
	if err != nil {
		return e.InternalServerError("Failed to load devices", err)
	}

	deviceNames := map[string]string{}
	allowed := map[string]bool{}
	allowAll := scope == "all"
	for _, d := range deviceRecords {
		deviceNames[d.Id] = d.GetString("name")
		switch {
		case scope == "healthy":
			if d.GetString("health_status") == "healthy" {
				allowed[d.Id] = true
			}
		case !allowAll: // a specific device id
			if d.Id == scope {
				allowed[d.Id] = true
			}
		}
	}
	inScope := func(device string) bool { return allowAll || allowed[device] }

	radioRecords, err := e.App.FindAllRecords("radios")
	if err != nil {
		return e.InternalServerError("Failed to load radios", err)
	}
	freqRecords, err := e.App.FindAllRecords("radio_frequencies")
	if err != nil {
		return e.InternalServerError("Failed to load radio frequencies", err)
	}
	htModeRecords, err := e.App.FindAllRecords("radio_ht_modes")
	if err != nil {
		return e.InternalServerError("Failed to load radio ht modes", err)
	}

	var radios []frequencyplan.Radio
	for _, r := range radioRecords {
		if !inScope(r.GetString("device")) {
			continue
		}
		radios = append(radios, frequencyplan.Radio{
			Device:    r.GetString("device"),
			Frequency: r.GetInt("frequency"),
			Htmode:    r.GetString("htmode"),
		})
	}
	var freqs []frequencyplan.Frequency
	for _, f := range freqRecords {
		if !inScope(f.GetString("device")) {
			continue
		}
		freqs = append(freqs, frequencyplan.Frequency{
			Device:    f.GetString("device"),
			Radio:     f.GetInt("radio"),
			Frequency: f.GetInt("frequency"),
			Flags:     f.GetStringSlice("flags"),
		})
	}
	var htModes []frequencyplan.HtModes
	for _, h := range htModeRecords {
		if !inScope(h.GetString("device")) {
			continue
		}
		htModes = append(htModes, frequencyplan.HtModes{
			Device: h.GetString("device"),
			Radio:  h.GetInt("radio"),
			Modes:  h.GetStringSlice("ht_modes"),
		})
	}

	// Device list for the selector, sorted by name.
	type deviceOption struct {
		Id   string `json:"id"`
		Name string `json:"name"`
	}
	devices := make([]deviceOption, 0, len(deviceRecords))
	for _, d := range deviceRecords {
		devices = append(devices, deviceOption{Id: d.Id, Name: d.GetString("name")})
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].Name < devices[j].Name })

	return e.JSON(200, map[string]any{
		"scope":   scope,
		"devices": devices,
		"bands":   frequencyplan.BuildOverview(radios, freqs, htModes, deviceNames),
	})
}

// apiWifiVersions groups radios by band and WiFi generation (the htmode
// prefix), for the dashboard's "WiFi Versions" chart. Band and generation are
// resolved with the same logic used to configure a radio (resolveRadioBand,
// htModeGenerationPrefix), so a radio with no band or htmode set of its own
// still lands in the right bucket.
func apiWifiVersions(e *core.RequestEvent) error {
	radioRecords, err := e.App.FindAllRecords("radios")
	if err != nil {
		return e.InternalServerError("Failed to load radios", err)
	}

	type bucketKey struct{ band, prefix string }
	counts := map[bucketKey]int{}
	htmodesByBucket := map[bucketKey]map[string]bool{}

	for _, r := range radioRecords {
		band := resolveRadioBand(e.App, r)
		if band != "2.4" && band != "5" && band != "6" {
			continue
		}

		htmode := r.GetString("htmode")
		key := bucketKey{band, htModeGenerationPrefix(htmode)}
		counts[key]++
		if htmodesByBucket[key] == nil {
			htmodesByBucket[key] = map[string]bool{}
		}
		htmodesByBucket[key][htmode] = true
	}

	bandDefs := []struct{ key, label string }{
		{"2.4", "2.4 GHz"},
		{"5", "5 GHz"},
		{"6", "6 GHz"},
	}
	prefixLabels := map[string]string{
		"EHT": "7 (EHT)",
		"VHT": "5 (VHT)",
		"HE":  "6 (HE)",
		"HT":  "4 (HT)",
		"":    "Auto",
	}
	// Display order, newest generation first.
	prefixOrder := []string{"EHT", "HE", "VHT", "HT", ""}

	type slice struct {
		Label  string `json:"label"`
		Prefix string `json:"prefix"`
		Count  int    `json:"count"`
		Filter string `json:"filter"`
	}
	type band struct {
		Key    string  `json:"key"`
		Label  string  `json:"label"`
		Slices []slice `json:"slices"`
	}

	var bands []band
	for _, bd := range bandDefs {
		min, max, _ := frequencyplan.BandFrequencyRange(bd.key)

		var slices []slice
		for _, prefix := range prefixOrder {
			key := bucketKey{bd.key, prefix}
			count := counts[key]
			if count == 0 {
				continue
			}

			var htmodeFilter string
			if prefix == "" {
				htmodeFilter = `htmode = ""`
			} else {
				var parts []string
				for m := range htmodesByBucket[key] {
					parts = append(parts, fmt.Sprintf(`htmode = "%s"`, m))
				}
				sort.Strings(parts)
				htmodeFilter = "(" + strings.Join(parts, " || ") + ")"
			}

			slices = append(slices, slice{
				Label:  prefixLabels[prefix],
				Prefix: prefix,
				Count:  count,
				Filter: fmt.Sprintf(`(band = "%s" || (band = "" && frequency >= %d && frequency <= %d)) && %s`,
					bd.key, min, max, htmodeFilter),
			})
		}

		if len(slices) > 0 {
			bands = append(bands, band{Key: bd.key, Label: bd.label, Slices: slices})
		}
	}

	return e.JSON(200, map[string]any{"bands": bands})
}

// signalTierNames are the client signal quality tiers, best first.
var signalTierNames = []string{"Excellent", "Good", "Fair", "Poor", "Critical"}

// signalTierFloors holds the lowest signal (dBm, inclusive) of every tier but the
// last, which is open-ended. It is the single source of truth for both the tier a
// client is counted in and the record filter that lists that tier's clients.
var signalTierFloors = []float64{-50, -70, -78, -85}

func signalTierIndex(signal float64) int {
	for i, floor := range signalTierFloors {
		if signal >= floor {
			return i
		}
	}
	return len(signalTierFloors)
}

// signalTierFilter returns the connected_clients filter matching exactly the
// clients signalTierIndex puts in tier i.
func signalTierFilter(i int) string {
	switch {
	case i == 0:
		return fmt.Sprintf("signal >= %g", signalTierFloors[0])
	case i >= len(signalTierFloors):
		return fmt.Sprintf("signal < %g", signalTierFloors[len(signalTierFloors)-1])
	default:
		return fmt.Sprintf("signal >= %g && signal < %g", signalTierFloors[i], signalTierFloors[i-1])
	}
}

// The dashboard's linear signal scale spans a fixed range so bars stay comparable
// between bands and across refreshes; clients outside it clamp into the end bins.
const (
	signalScaleMin = -90.0
	signalScaleMax = -30.0
	signalBinSize  = 5.0
)

func signalBinCount() int {
	return int((signalScaleMax - signalScaleMin) / signalBinSize)
}

// signalBinIndex is the bin-counting counterpart of signalTierIndex: it clamps
// signal into [0, signalBinCount()-1] so every client lands in a bin even when its
// signal falls outside the fixed scale.
func signalBinIndex(signal float64) int {
	n := signalBinCount()
	idx := int((signal - signalScaleMin) / signalBinSize)
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return idx
}

// signalBinFilter returns the connected_clients filter matching exactly the
// clients signalBinIndex puts in bin i of n; like signalTierFilter, the two end
// bins are open-ended so every client stays reachable from the UI.
func signalBinFilter(i, n int) string {
	lo := signalScaleMin + float64(i)*signalBinSize
	hi := lo + signalBinSize
	switch {
	case i == 0:
		return fmt.Sprintf("signal < %g", hi)
	case i >= n-1:
		return fmt.Sprintf("signal >= %g", lo)
	default:
		return fmt.Sprintf("signal >= %g && signal < %g", lo, hi)
	}
}

func signalBinLabel(i, n int) string {
	lo := signalScaleMin + float64(i)*signalBinSize
	hi := lo + signalBinSize
	switch {
	case i == 0:
		return fmt.Sprintf("below %g dBm", hi)
	case i >= n-1:
		return fmt.Sprintf("%g dBm and above", lo)
	default:
		return fmt.Sprintf("%g to %g dBm", lo, hi)
	}
}

type signalClient struct {
	Signal float64
	Band   string
}

type signalQualitySlice struct {
	Label  string `json:"label"`
	Tier   string `json:"tier"`
	Count  int    `json:"count"`
	Filter string `json:"filter"`
}

type signalQualityBin struct {
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Label  string  `json:"label"`
	Count  int     `json:"count"`
	Filter string  `json:"filter"`
}

type signalQualityBand struct {
	Key    string               `json:"key"`
	Label  string               `json:"label"`
	Slices []signalQualitySlice `json:"slices"`
	Bins   []signalQualityBin   `json:"bins"`
}

type signalQualityScale struct {
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	BinSize float64 `json:"binSize"`
}

// buildSignalQuality counts clients per signal tier and per signal-scale bin, both
// overall and per frequency band. Every tier and bin is always listed (with a zero
// count if empty) so they keep a stable order; 2.4 and 5 GHz are always returned
// and 6 GHz only when it has clients. Clients on any other band only count
// towards the overall totals.
func buildSignalQuality(clients []signalClient) (signalQualityBand, []signalQualityBand) {
	bandDefs := []struct{ key, label string }{
		{"2.4", "2.4 GHz"},
		{"5", "5 GHz"},
		{"6", "6 GHz"},
	}

	nbins := signalBinCount()
	overallTiers := make([]int, len(signalTierNames))
	overallBins := make([]int, nbins)
	perBandTiers := map[string][]int{}
	perBandBins := map[string][]int{}
	for _, bd := range bandDefs {
		perBandTiers[bd.key] = make([]int, len(signalTierNames))
		perBandBins[bd.key] = make([]int, nbins)
	}
	for _, c := range clients {
		tier := signalTierIndex(c.Signal)
		bin := signalBinIndex(c.Signal)
		overallTiers[tier]++
		overallBins[bin]++
		if counts, ok := perBandTiers[c.Band]; ok {
			counts[tier]++
			perBandBins[c.Band][bin]++
		}
	}

	slices := func(counts []int, extraFilter string) []signalQualitySlice {
		out := make([]signalQualitySlice, 0, len(counts))
		for i, count := range counts {
			filter := signalTierFilter(i)
			if extraFilter != "" {
				filter += " && " + extraFilter
			}
			out = append(out, signalQualitySlice{
				Label:  signalTierNames[i],
				Tier:   strings.ToLower(signalTierNames[i]),
				Count:  count,
				Filter: filter,
			})
		}
		return out
	}

	bins := func(counts []int, extraFilter string) []signalQualityBin {
		n := len(counts)
		out := make([]signalQualityBin, 0, n)
		for i, count := range counts {
			lo := signalScaleMin + float64(i)*signalBinSize
			hi := lo + signalBinSize
			filter := signalBinFilter(i, n)
			if extraFilter != "" {
				filter += " && " + extraFilter
			}
			out = append(out, signalQualityBin{
				Min:    lo,
				Max:    hi,
				Label:  signalBinLabel(i, n),
				Count:  count,
				Filter: filter,
			})
		}
		return out
	}

	bands := []signalQualityBand{}
	for _, bd := range bandDefs {
		tierCounts := perBandTiers[bd.key]
		total := 0
		for _, n := range tierCounts {
			total += n
		}
		if bd.key == "6" && total == 0 {
			continue
		}
		bandFilter := fmt.Sprintf(`band = "%s"`, bd.key)
		bands = append(bands, signalQualityBand{
			Key:    bd.key,
			Label:  bd.label,
			Slices: slices(tierCounts, bandFilter),
			Bins:   bins(perBandBins[bd.key], bandFilter),
		})
	}

	overall := signalQualityBand{
		Key:    "all",
		Label:  "All",
		Slices: slices(overallTiers, ""),
		Bins:   bins(overallBins, ""),
	}
	return overall, bands
}

// apiClientSignalQuality counts the connected clients per signal quality tier and
// per signal-scale bin, overall and per frequency band, for the dashboard's
// "Client Signal Quality" card. Each slice/bin carries the filter that lists its
// clients.
func apiClientSignalQuality(e *core.RequestEvent) error {
	records, err := e.App.FindAllRecords("connected_clients")
	if err != nil {
		return e.InternalServerError("Failed to load connected clients", err)
	}

	clients := make([]signalClient, 0, len(records))
	for _, r := range records {
		clients = append(clients, signalClient{Signal: r.GetFloat("signal"), Band: r.GetString("band")})
	}

	overall, bands := buildSignalQuality(clients)
	scale := signalQualityScale{Min: signalScaleMin, Max: signalScaleMax, BinSize: signalBinSize}
	return e.JSON(200, map[string]any{"overall": overall, "bands": bands, "scale": scale})
}

func apiNetworkOverview(e *core.RequestEvent) error {
	deviceRecords, err := e.App.FindAllRecords("devices")
	if err != nil {
		return e.InternalServerError("Failed to load devices", err)
	}

	// Device list for the selector, sorted by name. Ip is the device's last-known
	// address, used by the UI to link to its LuCI package manager. Health mirrors the
	// devices.health_status select so the UI can badge healthy/unhealthy.
	type deviceOption struct {
		Id     string `json:"id"`
		Name   string `json:"name"`
		Ip     string `json:"ip"`
		Health string `json:"health"`
	}
	devices := make([]deviceOption, 0, len(deviceRecords))
	for _, d := range deviceRecords {
		devices = append(devices, deviceOption{
			Id:     d.Id,
			Name:   d.GetString("name"),
			Ip:     d.GetString("ip_address"),
			Health: d.GetString("health_status"),
		})
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].Name < devices[j].Name })

	scope := e.Request.URL.Query().Get("device")
	if scope == "" && len(devices) > 0 {
		scope = devices[0].Id
	}

	// macOwners maps a known MAC to the opensoho device that owns it. The devices
	// table holds each device's primary MAC; interfaces add per-interface MACs as a
	// fallback without overwriting a devices-table hit.
	macOwners := map[string]string{}
	for _, d := range deviceRecords {
		if mac := d.GetString("mac_address"); mac != "" {
			macOwners[mac] = d.Id
		}
	}
	interfaceRecords, err := e.App.FindAllRecords("interfaces")
	if err != nil {
		return e.InternalServerError("Failed to load interfaces", err)
	}
	for _, i := range interfaceRecords {
		mac := i.GetString("mac_address")
		if mac == "" {
			continue
		}
		if _, ok := macOwners[mac]; !ok {
			macOwners[mac] = i.GetString("device")
		}
	}

	lldpRecords, err := e.App.FindAllRecords("lldp")
	if err != nil {
		return e.InternalServerError("Failed to load lldp neighbours", err)
	}
	var rows []lldp.Row
	for _, r := range lldpRecords {
		if r.GetString("device") != scope {
			continue
		}
		rows = append(rows, lldp.Row{
			Port: r.GetString("port"),
			Name: r.GetString("neighbor_name"),
			Mac:  r.GetString("neighbor_mac_address"),
		})
	}

	// Known ports come from the ethernet collection, annotated with the bridge each
	// belongs to (bridges.ethernet lists the member ethernet-record ids).
	bridgeRecords, err := e.App.FindAllRecords("bridges")
	if err != nil {
		return e.InternalServerError("Failed to load bridges", err)
	}
	bridgeOfEth := map[string]string{} // ethernet record id -> bridge name
	for _, b := range bridgeRecords {
		if b.GetString("device") != scope {
			continue
		}
		for _, ethId := range b.GetStringSlice("ethernet") {
			bridgeOfEth[ethId] = b.GetString("name")
		}
	}
	// The VLAN config of a port is the port_tagging record of ethernet.config,
	// colored in the UI by its untagged VLAN.
	vlanRecords, err := e.App.FindAllRecords("vlan")
	if err != nil {
		return e.InternalServerError("Failed to load vlans", err)
	}
	vlanNames := map[string]string{} // vlan record id -> name
	for _, v := range vlanRecords {
		vlanNames[v.Id] = v.GetString("name")
	}
	portTaggingRecords, err := e.App.FindAllRecords("port_tagging")
	if err != nil {
		return e.InternalServerError("Failed to load port tagging", err)
	}
	portTaggings := map[string]*core.Record{} // port_tagging record id -> record
	for _, pt := range portTaggingRecords {
		portTaggings[pt.Id] = pt
	}
	ethernetRecords, err := e.App.FindAllRecords("ethernet")
	if err != nil {
		return e.InternalServerError("Failed to load ethernet ports", err)
	}
	var ports []lldp.EthernetPort
	for _, et := range ethernetRecords {
		if et.GetString("device") != scope {
			continue
		}
		port := lldp.EthernetPort{
			Id:     et.Id,
			Name:   et.GetString("name"),
			Speed:  et.GetString("speed"),
			Bridge: bridgeOfEth[et.Id],
		}
		if pt := portTaggings[et.GetString("config")]; pt != nil {
			port.PortTaggingName = pt.GetString("name")
			port.UntaggedVlan = vlanNames[pt.GetString("untagged")]
		}
		ports = append(ports, port)
	}

	// PoE draw per port (watts). A port present here is PoE-capable, so the UI
	// renders the PoE column; the whole column is hidden when no port has PoE.
	poeRecords, err := e.App.FindAllRecords("poe")
	if err != nil {
		return e.InternalServerError("Failed to load poe ports", err)
	}
	poeByPort := map[string]float64{}
	for _, pr := range poeRecords {
		if pr.GetString("device") != scope {
			continue
		}
		poeByPort[pr.GetString("port")] = pr.GetFloat("consumption")
	}

	return e.JSON(200, map[string]any{
		"scope":   scope,
		"devices": devices,
		"ports":   lldp.BuildPortOverview(ports, rows, macOwners, poeByPort),
	})
}

func generateWifiQr(wifi *core.Record) (*bytes.Buffer, error) {
	buf := new(bytes.Buffer)
	encProto, err := wifiqr.NewEncryptionProtocol("wpa") // Let's hardcode to WPA for now
	if err != nil {
		fmt.Println("Invalid encryption:", err)
		return buf, err
	}
	qrconfig := wifiqr.NewConfig(wifi.GetString("ssid"), wifi.GetString("key"), encProto, false /*hidden*/)
	qr, err := wifiqr.InitCode(qrconfig)
	if err != nil {
		fmt.Println("Invalid encryption:", err)
		return buf, err
	}
	err = png.Encode(buf, qr.Image(256))
	if err != nil {
		log.Fatalf("Failed to encode PNG: %v", err)
	}
	return buf, nil
}

func findClientPsksForWifi(app core.App, wifi *core.Record) []*core.Record {
	records, err := app.FindAllRecords("wifi_client_psk",
		dbx.NewExp("wifi = {:wifi}", dbx.Params{"wifi": wifi.Id}))
	if err != nil {
		fmt.Println("Failed to fetch client psks for wifi", wifi)
		return nil
	}
	return records
}

func generateHostApdPskForWifi(app core.App, wifi *core.Record, wifiname string) string {
	return generateHostApdPsk(app, findClientPsksForWifi(app, wifi), wifiname)
}

// clientPsksHaveVlan reports whether any client PSK assigns its clients a VLAN.
func clientPsksHaveVlan(client_psks []*core.Record) bool {
	for _, client_psk := range client_psks {
		if client_psk.GetString("vlan") != "" {
			return true
		}
	}
	return false
}
func generateHostApdPsk(app core.App, client_psks []*core.Record, wifiname string) string {
	output := ""
	for _, client_psk := range client_psks {
		errs := app.ExpandRecord(client_psk, []string{"clients", "vlan"}, nil)
		if len(errs) > 0 {
			log.Println(errs)
			continue
		}
		vlanconfig := ""
		if vlan := client_psk.ExpandedOne("vlan"); vlan != nil {
			vlanconfig = fmt.Sprintf("        option vid '%d'\n", vlan.GetInt("number"))
		}
		clients := []string{"00:00:00:00:00:00"}
		if clientrecords := client_psk.ExpandedAll("clients"); len(clientrecords) > 0 {
			clients = []string{}
			for _, clientrecord := range clientrecords {
				clients = append(clients, clientrecord.GetString("mac_address"))
			}
			// Sorts macs for a stable config
			sort.Slice(clients, func(i, j int) bool {
				return clients[i] < clients[j]
			})
		}
		password := client_psk.GetString("password")
		for num, client := range clients {
			output += fmt.Sprintf(`
config wifi-station 'psk_%[5]s_%[3]s_%[6]d'
        option iface '%[3]s'
        option key '%[1]s'
        option mac '%[2]s'
%[4]s`, uciQuote(password), client, wifiname, vlanconfig, client_psk.Id, num)
		}
	}
	return output
}

func generateHostApdVlanConfig(app core.App) string {
	vlans, err := app.FindAllRecords("vlan", dbx.NewExp("true"))
	if err != nil {
		fmt.Println(err)
		return ""
	}
	return generateHostApdVlanMap(vlans)
}

func generateHostApdVlanMap(vlans []*core.Record) string {
	sort.Slice(vlans, func(i, j int) bool {
		return vlans[i].GetInt("number") < vlans[j].GetInt("number")
	})
	output := ""
	for _, vlan := range vlans {
		vlanNumber := vlan.GetInt("number")
		if !isValidVlanNumber(vlanNumber) {
			continue
		}
		// The name is the suffix OpenWRT appends to the AP interface, and the
		// result must fit IFNAMSIZ: "phy0.1-ap0" leaves 4 characters, so
		// "phy0.1-ap0-4094" is exactly the 15 the kernel allows. Longer fails
		// to be created and takes the AP down with it.
		output += fmt.Sprintf(`
config wifi-vlan 'wifi_vlan_%[1]d'
        option name '%[1]d'
        option network '%[2]s'
        option vid '%[1]d'
`, vlanNumber, vlan.GetString("name"))
	}
	return output
}
