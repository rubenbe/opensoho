package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"github.com/stretchr/testify/assert"
)

func TestOpenwrtVersion(t *testing.T) {
	tests := []struct {
		os       string
		expected string
	}{
		{"OpenWrt 25.12.5 r33051-f5dae5ece4", "25.12.5"},
		{"OpenWrt 24.10.0", "24.10.0"},
		{"OpenWrt 25.12.0-rc2 r32000-0123456789", "25.12.0-rc2"},
		{"OpenWrt 24.10-SNAPSHOT r28500-0123456789", "24.10-SNAPSHOT"},
		{"OpenWrt SNAPSHOT r33000-0123456789", "SNAPSHOT"},
		{"25.12.5", "25.12.5"},
		{"OpenWrt", ""},
		{"OpenWrt r33051-f5dae5ece4", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.os, func(t *testing.T) {
			assert.Equal(t, tt.expected, openwrtVersion(tt.os))
		})
	}
}

func TestCountOpenwrtVersions(t *testing.T) {
	t.Run("revisions of the same version are counted together", func(t *testing.T) {
		assert.Equal(t, []openwrtVersionCount{
			{Version: "24.10.0", Count: 3, Os: []string{"OpenWrt 24.10.0", "OpenWrt 24.10.0 r27904"}},
		}, countOpenwrtVersions([]string{"OpenWrt 24.10.0 r27904", "OpenWrt 24.10.0", "OpenWrt 24.10.0 r27904"}))
	})

	t.Run("newest first, unknown last", func(t *testing.T) {
		var got []string
		for _, v := range countOpenwrtVersions([]string{
			"24.10.9", "", "25.12.0-rc1", "24.10-SNAPSHOT", "SNAPSHOT", "24.10.10", "25.12.0", "25.12.0-rc2",
		}) {
			got = append(got, v.Version)
		}
		assert.Equal(t, []string{
			"SNAPSHOT", "25.12.0", "25.12.0-rc2", "25.12.0-rc1", "24.10-SNAPSHOT", "24.10.10", "24.10.9", "",
		}, got)
	})
}

func TestApiOpenwrtVersions(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	call := func() string {
		event := core.RequestEvent{}
		event.App = app
		event.Request = httptest.NewRequest(http.MethodGet, "/api/v1/openwrt-versions", nil)
		rec := httptest.NewRecorder()
		event.Response = rec
		assert.Nil(t, apiOpenwrtVersions(&event))
		assert.Equal(t, 200, rec.Code)
		return rec.Body.String()
	}

	// an empty list, not null
	assert.JSONEq(t, `{"versions": []}`, call())

	for _, os := range []string{"OpenWrt 24.10.1 r28427", "OpenWrt 25.12.5 r33051", "OpenWrt 24.10.1 r28427", ""} {
		d := core.NewRecord(devicecollection)
		d.Set("health_status", "healthy")
		d.Set("os", os)
		assert.Nil(t, app.Save(d))
	}

	assert.JSONEq(t, `{"versions": [
		{"version": "25.12.5", "count": 1, "os": ["OpenWrt 25.12.5 r33051"]},
		{"version": "24.10.1", "count": 2, "os": ["OpenWrt 24.10.1 r28427"]},
		{"version": "", "count": 1, "os": [""]}
	]}`, call())
}
