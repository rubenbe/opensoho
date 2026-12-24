package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/logger"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/liyue201/goqr"
	"github.com/rubenbe/opensoho/htmodes"
	"github.com/rubenbe/opensoho/lldp"
	"github.com/rubenbe/opensoho/records"
	"github.com/stretchr/testify/assert"
)

/*
const testDataDir = "./test_pb_data"

func generateToken(collectionNameOrId string, email string) (string, error) {
	app, err := tests.NewTestApp(testDataDir)
	if err != nil {
		return "", err
	}
	defer app.Cleanup()

	record, err := app.FindAuthRecordByEmail(collectionNameOrId, email)
	if err != nil {
		return "", err
	}

	return record.NewAuthToken()
}*/

func TestGetDataDirPath(t *testing.T) {
	path, err := GetDataDirPath()
	assert.Equal(t, nil, err)
	cwdpath, err := os.Getwd()
	assert.Equal(t, nil, err)
	assert.Equal(t, cwdpath, path, "verify the working directory defaults to the current directory")

	// Pretend to run in a container
	os.Setenv("KO_DATA_PATH", "/var/run/ko")
	path, err = GetDataDirPath()
	// Unset it before any asserts
	os.Unsetenv("KO_DATA_PATH")

	assert.Equal(t, nil, err)
	assert.Equal(t, "/ko-app", path, "verify the working directory has changed in the container")

	// Pretend to run in a container
	os.Setenv("KO_DATA_PATH", "/something")
	path, err = GetDataDirPath()
	// Unset it before any asserts
	os.Unsetenv("KO_DATA_PATH")

	assert.Equal(t, nil, err)
	assert.Equal(t, cwdpath, path, "verify the working directory only changes with a specific ko data path")
}

func TestReportStatusEndpoint(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	// Add a device
	d1 := core.NewRecord(devicecollection)
	d1.Id = "a3qnbxklglw121g"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("config_status", "healthy")
	d1.Set("key", "aaaabbbbccccddddaaaabbbbccccdddd")
	err := app.Save(d1)
	assert.Equal(t, nil, err)
	{

		// Setup fake report-status event
		event := core.RequestEvent{}
		reqbody := strings.NewReader(url.Values{
			"status":       {"error"},
			"key":          {"aaaabbbbccccddddaaaabbbbccccdddd"},
			"error_reason": {"something"},
		}.Encode())
		event.Request, err = http.NewRequest("POST", "/controller/report-status/somethindevice1/", reqbody)

		event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec

		err = handleDeviceStatusUpdate(&event)
		assert.Equal(t, nil, err)

		// Check the response
		httpResponse := rec.Result()

		defer httpResponse.Body.Close()
		body, err := io.ReadAll(httpResponse.Body)
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, httpResponse.StatusCode)
		assert.Equal(t, "report-result: success\ncurrent-status: error\n", string(body))
	}

	// Check the updated record
	record, err := app.FindRecordById("devices", d1.Id)
	assert.Equal(t, nil, err)
	assert.Equal(t, "a3qnbxklglw121g", record.Id)
	assert.Equal(t, "error", record.GetString("config_status"))
	assert.Equal(t, "something", record.GetString("error_reason"))

	// Second step is to reset it to healthy
	{
		event := core.RequestEvent{}
		reqbody := strings.NewReader(url.Values{
			"status": {"healthy"},
			"key":    {"aaaabbbbccccddddaaaabbbbccccdddd"},
		}.Encode())
		event.Request, err = http.NewRequest("POST", "/controller/report-status/somethindevice1/", reqbody)

		event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec

		err = handleDeviceStatusUpdate(&event)
		assert.Equal(t, nil, err)

		// Check the response
		httpResponse := rec.Result()

		defer httpResponse.Body.Close()
		body, err := io.ReadAll(httpResponse.Body)
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, httpResponse.StatusCode)
		assert.Equal(t, "report-result: success\ncurrent-status: healthy\n", string(body))
	}

	// Check the updated record
	// Error reason should be reset and status back to healthy
	record, err = app.FindRecordById("devices", d1.Id)
	assert.Equal(t, nil, err)
	assert.Equal(t, "a3qnbxklglw121g", record.Id)
	assert.Equal(t, "healthy", record.GetString("config_status"))
	assert.Equal(t, "", record.GetString("error_reason"))
}

func TestRegenerateAllDeviceConfigs(t *testing.T) {
	app, _ := tests.NewTestApp()
	devicecollection := setupConfigGenCollections(t, app)

	// A device whose stored config is empty: regeneration must produce a
	// config and flip config_status to "modified".
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("config_status", "applied")
	assert.Nil(t, app.Save(d1))

	regenerateAllDeviceConfigs(app)

	record, err := app.FindRecordById("devices", d1.Id)
	assert.Nil(t, err)
	assert.Equal(t, "modified", record.GetString("config_status"))
	assert.NotEmpty(t, record.GetString("config"))

	// The checksum is now stored. Mark the device "applied" again and
	// regenerate: the generated output is unchanged, so saveDeviceConfig must
	// skip the write and leave config_status untouched (no spurious "modified").
	storedConfig := record.GetString("config")
	record.Set("config_status", "applied")
	assert.Nil(t, app.Save(record))

	regenerateAllDeviceConfigs(app)

	record, err = app.FindRecordById("devices", d1.Id)
	assert.Nil(t, err)
	assert.Equal(t, "applied", record.GetString("config_status"))
	assert.Equal(t, storedConfig, record.GetString("config"))
}

// TestDeviceCreateDoesNotRecurse guards against issue #62: creating a device
// recursed forever and crashed with a stack overflow. A real regression here
// is an unrecoverable crash rather than a failing assertion, so instead of
// waiting for that, a guard hook at a lower priority (runs before the
// production hook) counts entries and fails fast on the second one.
func TestDeviceCreateDoesNotRecurse(t *testing.T) {
	app, _ := tests.NewTestApp()
	devicecollection := setupConfigGenCollections(t, app)
	bindAppHooks(app, "testsecret", true)

	var entries atomic.Int32
	app.OnRecordCreateExecute("devices").Bind(&hook.Handler[*core.RecordEvent]{
		Id: "issue62_guard",
		Func: func(e *core.RecordEvent) error {
			if entries.Add(1) > 1 {
				return errors.New("devices create hook re-entered: config save recursed (issue #62)")
			}
			return e.Next()
		},
		Priority: -100,
	})

	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	d.Set("key", "aaaabbbbccccddddaaaabbbbccccdddd")
	assert.NoError(t, app.Save(d))
	assert.EqualValues(t, 1, entries.Load())

	// The create must have actually gone through: the record is persisted...
	record, err := app.FindRecordById("devices", d.Id)
	assert.NoError(t, err)
	assert.Equal(t, "modified", record.GetString("config_status"))
	assert.NotEmpty(t, record.GetString("config"))

	// ...and the generated tarball reached storage, not just the DB column.
	fsys, err := app.NewFilesystem()
	assert.NoError(t, err)
	defer fsys.Close()
	exists, err := fsys.Exists(record.BaseFilesPath() + "/" + record.GetString("config"))
	assert.NoError(t, err)
	assert.True(t, exists)
}

// updateDeviceRequest saves record through the update request hooks, as an
// edit in the UI or the API does.
func updateDeviceRequest(t *testing.T, app core.App, record *core.Record) {
	event := &core.RecordRequestEvent{
		RequestEvent: &core.RequestEvent{App: app},
		Collection:   record.Collection(),
		Record:       record,
	}
	err := app.OnRecordUpdateRequest().Trigger(event, func(e *core.RecordRequestEvent) error {
		return e.App.Save(e.Record)
	})
	assert.Nil(t, err)
}

func TestDeviceUpdateRegeneratesConfig(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()
	devicecollection := setupConfigGenCollections(t, app)
	clientcollection, err := app.FindCollectionByNameOrId("clients")
	assert.Nil(t, err)
	bindAppHooks(app, "testsecret", true)
	app.OnRecordUpdateRequest("devices").BindFunc(onDeviceUpdateRequest)

	d := core.NewRecord(devicecollection)
	d.Set("name", "Keuken AP")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))
	// The device downloaded and applied its config
	d.Set("config_status", "applied")
	assert.Nil(t, app.Save(d))
	appliedConfig := d.GetString("config")

	// An update that doesn't end up in the config leaves it applied
	d.Set("notes", "next to the fridge")
	updateDeviceRequest(t, app, d)
	d, err = app.FindRecordById("devices", d.Id)
	assert.Nil(t, err)
	assert.Equal(t, "applied", d.GetString("config_status"))
	assert.Equal(t, appliedConfig, d.GetString("config"))

	// A rename changes the hostname in the config
	d.Set("name", "Living AP")
	updateDeviceRequest(t, app, d)
	d, err = app.FindRecordById("devices", d.Id)
	assert.Nil(t, err)
	assert.Equal(t, "modified", d.GetString("config_status"))
	assert.NotEqual(t, appliedConfig, d.GetString("config"))

	// Until the device applies it, it still reports the old hostname, which
	// must not undo the rename
	postResourcesMonitoring(t, app, d, clientcollection, "current=true",
		`{"type": "DeviceMonitoring", "interfaces": [], "general": {"hostname": "Keuken-AP"}}`)
	d, err = app.FindRecordById("devices", d.Id)
	assert.Nil(t, err)
	assert.Equal(t, "Living AP", d.GetString("name"))
}

func TestRegisterEndpoint(t *testing.T) {
	// setup the test ApiScenario app instance
	setupTestApp := func(t testing.TB) *tests.TestApp {
		testApp, err := tests.NewTestApp()
		if err != nil {
			t.Fatal(err)
		}
		// no need to cleanup since scenario.Test() will do that for us
		// defer testApp.Cleanup()

		setupConfigGenCollections(t, testApp)
		bindAppHooks(testApp, "testsecret", true)

		return testApp
	}

	scenarios := []tests.ApiScenario{
		{
			Name:            "try with different http method GET",
			Method:          http.MethodGet,
			URL:             "/controller/register/",
			ExpectedStatus:  404,
			ExpectedContent: []string{"\"data\":{}"},
			TestAppFactory:  setupTestApp,
		},
		{
			Name:            "try with http method POST",
			Method:          http.MethodPost,
			URL:             "/controller/register/",
			ExpectedStatus:  403,
			ExpectedContent: []string{"\"data\":{}"},
			TestAppFactory:  setupTestApp,
		},
		{
			Name:           "POST with data",
			Method:         http.MethodPost,
			URL:            "/controller/register/",
			ExpectedStatus: 403,
			Headers: map[string]string{
				"Content-Type": "application/x-www-form-urlencoded",
			},
			Body: strings.NewReader(url.Values{
				"backend":     {""},
				"key":         {""},
				"secret":      {""},
				"name":        {""},
				"hardware_id": {""},
				"mac_address": {""},
				"model":       {""},
				"os":          {""},
				"system":      {""},
			}.Encode()),
			ExpectedContent: []string{"\"data\":{}"},
			TestAppFactory:  setupTestApp,
		},
		{
			// Regression test for issue #62 (previously hung forever).
			Name:           "POST with valid data",
			Method:         http.MethodPost,
			URL:            "/controller/register/",
			ExpectedStatus: 201,
			Headers: map[string]string{
				"Content-Type": "application/x-www-form-urlencoded",
			},
			Body: strings.NewReader(url.Values{
				"backend":     {"netjsonconfig.OpenWrt"},
				"key":         {"0123456789abcdef0123456789abcdef"},
				"secret":      {"testsecret"},
				"name":        {""},
				"hardware_id": {""},
				"mac_address": {""},
				"model":       {""},
				"os":          {""},
				"system":      {""},
			}.Encode()),
			ExpectedContent: []string{"registration-result: success", "is-new: 1"},
			TestAppFactory:  setupTestApp,
		},
	}

	for _, scenario := range scenarios {
		scenario.Test(t)
	}
}

func TestKeyNotValidIsLogged(t *testing.T) {
	scenario := tests.ApiScenario{
		Name:            "checksum with a key that is not 32 characters",
		Method:          http.MethodGet,
		URL:             "/controller/checksum/some-uuid/?key=tooshort",
		ExpectedStatus:  403,
		ExpectedContent: []string{"\"data\":{}"},
		TestAppFactory: func(t testing.TB) *tests.TestApp {
			testApp, err := tests.NewTestApp()
			if err != nil {
				t.Fatal(err)
			}
			// The test app ships with log retention disabled, which drops every log.
			testApp.Settings().Logs.MaxDays = 1
			bindAppHooks(testApp, "testsecret", true)
			return testApp
		},
		AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
			h, ok := app.Logger().Handler().(*logger.BatchHandler)
			if !ok {
				t.Fatal("expected a logger.BatchHandler")
			}
			if err := h.WriteAll(context.WithValue(context.Background(), logger.BlockKey, true)); err != nil {
				t.Fatal(err)
			}

			logs := []*core.Log{}
			err := app.LogQuery().
				AndWhere(dbx.HashExp{"message": "Device authentication failed: key not valid, expected 32 characters"}).
				All(&logs)
			if err != nil {
				t.Fatal(err)
			}
			if assert.Len(t, logs, 1) {
				assert.Equal(t, 4, logs[0].Level)
				assert.EqualValues(t, 8, logs[0].Data["keyLength"])
				assert.Equal(t, "/controller/checksum/some-uuid/", logs[0].Data["path"])
				assert.NotEmpty(t, logs[0].Data["userIP"])
			}
		},
	}
	scenario.Test(t)
}

func TestHandleBridgeMonitoring(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	interfacescollection := setupInterfacesCollection(t, app)
	bridgescollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	// Add a device to start with
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)

	statistics := Statistics{
		TxBytes: 100 * 1000 * 1000,
		RxBytes: 200 * 1000 * 1000,
	}

	// Add an interface
	iface := Interface{
		Name:       "br-lan123",
		Speed:      "10000F",
		Statistics: &statistics,
		BridgeMembers: []string{
			"lan2",
			"phy1-ap0",
		},
	}

	err = handleBridgeMonitoring(app, iface, d1, bridgescollection, interfacescollection, ethernetcollection)
	//assert.Equal(t, "Unknown bridge member phy1-ap0", err.Error())
	assert.Nil(t, err)
	records, err := app.FindAllRecords("bridges")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(records))
	assert.Equal(t, "somethindevice1", records[0].GetString("device"))
	assert.Equal(t, 100*1000*1000, records[0].GetInt("tx_bytes"))
	assert.Equal(t, 200*1000*1000, records[0].GetInt("rx_bytes"))
	assert.Equal(t, []string{}, records[0].GetStringSlice("ethernet"))
	assert.Equal(t, []string{}, records[0].GetStringSlice("wifi"))

	// Now add a Wifi interface only
	w1 := core.NewRecord(interfacescollection)
	w1.Id = "wifiwifidevice1"
	fmt.Println(d1)
	w1.Set("device", d1.Id)
	w1.Set("interface", "phy1-ap0")
	w1.Set("band", "2.4")
	err = app.Save(w1)
	assert.Equal(t, nil, err)

	err = handleBridgeMonitoring(app, iface, d1, bridgescollection, interfacescollection, ethernetcollection)
	//assert.Equal(t, "Unknown bridge member lan2", err.Error())
	assert.Nil(t, err)

	// Now add an Ethernet interface too
	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "ethernetdevice1"
	e1.Set("device", d1.Id)
	e1.Set("name", "lan2")
	err = app.Save(e1)
	assert.Equal(t, nil, err)

	err = handleBridgeMonitoring(app, iface, d1, bridgescollection, interfacescollection, ethernetcollection)
	assert.Equal(t, nil, err)

	records, err = app.FindAllRecords("bridges")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(records))
	assert.Equal(t, "somethindevice1", records[0].GetString("device"))
	assert.Equal(t, 100*1000*1000, records[0].GetInt("tx_bytes"))
	assert.Equal(t, 200*1000*1000, records[0].GetInt("rx_bytes"))
	// Everything good!
	assert.Equal(t, []string{"ethernetdevice1"}, records[0].GetStringSlice("ethernet"))
	assert.Equal(t, []string{"wifiwifidevice1"}, records[0].GetStringSlice("wifi"))
	// Now make the lookup ambigious by adding a wifi ap to the ethernet collection
	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "ethernetdevice2"
	e2.Set("device", d1.Id)
	e2.Set("name", "phy1-ap0")
	err = app.Save(e2)
	assert.Equal(t, nil, err)

	err = handleBridgeMonitoring(app, iface, d1, bridgescollection, interfacescollection, ethernetcollection)
	assert.Equal(t, "Ambigious bridge member phy1-ap0", err.Error())

	records, err = app.FindAllRecords("bridges")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(records))
	assert.Equal(t, "somethindevice1", records[0].GetString("device"))
	assert.Equal(t, 100*1000*1000, records[0].GetInt("tx_bytes"))
	assert.Equal(t, 200*1000*1000, records[0].GetInt("rx_bytes"))
	// Bridge members should be emptied again
	assert.Equal(t, []string{}, records[0].GetStringSlice("ethernet"))
	assert.Equal(t, []string{}, records[0].GetStringSlice("wifi"))
}

func TestHandleEthernetMonitoring(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, vlancollection)
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)

	// Initial without statistics
	iface := Interface{
		Name:  "blah1",
		Speed: "10000F",
	}

	handleEthernetMonitoring(app, iface, d1, ethernetcollection)
	records, err := app.FindAllRecords("ethernet")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(records))
	assert.Equal(t, "somethindevice1", records[0].GetString("device"))
	assert.Equal(t, "10000F", records[0].GetString("speed"))
	assert.Equal(t, 0, records[0].GetInt("tx_bytes"))
	assert.Equal(t, 0, records[0].GetInt("rx_bytes"))

	// Update with statistics
	statistics := Statistics{
		TxBytes: 100 * 1000 * 1000,
		RxBytes: 200 * 1000 * 1000,
	}
	iface = Interface{
		Name:       "blah1",
		Speed:      "100F",
		Statistics: &statistics,
	}

	handleEthernetMonitoring(app, iface, d1, ethernetcollection)
	records, err = app.FindAllRecords("ethernet")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(records))
	assert.Equal(t, "somethindevice1", records[0].GetString("device"))
	assert.Equal(t, "100F", records[0].GetString("speed"))
	assert.Equal(t, 100*1000*1000, records[0].GetInt("tx_bytes"))
	assert.Equal(t, 200*1000*1000, records[0].GetInt("rx_bytes"))

	// Add a second interface
	iface = Interface{
		Name:       "blah2",
		Speed:      "1000F",
		Statistics: &statistics,
	}
	handleEthernetMonitoring(app, iface, d1, ethernetcollection)
	records, err = app.FindAllRecords("ethernet")
	assert.Equal(t, nil, err)
	assert.Equal(t, 2, len(records))

	assert.Equal(t, "somethindevice1", records[0].GetString("device"))
	assert.Equal(t, "100F", records[0].GetString("speed"))
	assert.Equal(t, 100*1000*1000, records[0].GetInt("tx_bytes"))
	assert.Equal(t, 200*1000*1000, records[0].GetInt("rx_bytes"))

	assert.Equal(t, "somethindevice1", records[1].GetString("device"))
	assert.Equal(t, "1000F", records[1].GetString("speed"))
	assert.Equal(t, 100*1000*1000, records[1].GetInt("tx_bytes"))
	assert.Equal(t, 200*1000*1000, records[1].GetInt("rx_bytes"))

}

// Concurrent monitoring posts for the same device must not run their
// read-then-write upsert at the same time, otherwise duplicate ethernet
// records slip through. keyedMutex is what guarantees that serialization.
func TestKeyedMutexSerializesSameKey(t *testing.T) {
	var km keyedMutex
	const goroutines = 50
	var active, maxActive int32
	var wg sync.WaitGroup

	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			unlock, ok := km.Lock(context.Background(), "device-1")
			assert.True(t, ok)
			defer unlock()

			cur := atomic.AddInt32(&active, 1)
			for { // track the peak concurrency observed inside the section
				m := atomic.LoadInt32(&maxActive)
				if cur <= m || atomic.CompareAndSwapInt32(&maxActive, m, cur) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			atomic.AddInt32(&active, -1)
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(1), maxActive, "same-key critical sections must not overlap")
}

// Different devices are independent, so their locks must not block each other.
func TestKeyedMutexAllowsDifferentKeys(t *testing.T) {
	var km keyedMutex
	const goroutines = 10
	var wg sync.WaitGroup
	release := make(chan struct{})
	entered := make(chan struct{}, goroutines)

	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(i int) {
			defer wg.Done()
			unlock, ok := km.Lock(context.Background(), fmt.Sprintf("device-%d", i))
			assert.True(t, ok)
			defer unlock()
			entered <- struct{}{}
			<-release // hold the lock until every distinct key has entered
		}(i)
	}

	for i := 0; i < goroutines; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("distinct keys blocked each other")
		}
	}
	close(release)
	wg.Wait()
}

// A held lock must not block its waiter forever: once ctx is done, Lock
// gives up and reports failure instead of hanging.
func TestKeyedMutexLockTimesOut(t *testing.T) {
	var km keyedMutex

	unlock, ok := km.Lock(context.Background(), "device-1")
	assert.True(t, ok)
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, ok = km.Lock(ctx, "device-1")
	assert.False(t, ok, "Lock should fail once ctx expires while the key is held")
	assert.True(t, time.Since(start) >= 20*time.Millisecond)
}

func TestHandleDeviceInfoUpdate(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Equal(t, nil, err)

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	id, err := hexToPocketBaseID("0123456789abcdef0123456789abcdef")
	assert.Equal(t, nil, err)
	assert.Equal(t, "2fapl4n1azs5kkw", id)

	{
		d1 := core.NewRecord(devicecollection)
		d1.Id = id
		d1.Set("name", "the_device1")
		d1.Set("health_status", "healthy")
		d1.Set("ip_address", "8.8.8.8")
		d1.Set("key", "0123456789abcdef0123456789abcdef")
		d1.Set("model", "old router model")
		d1.Set("os", "old openwrt")
		d1.Set("system", "old system")
		d1.Set("uuid", "44ee4fee-1a20-470e-9044-ad9df88a0889")
		err = app.Save(d1)
		assert.Equal(t, nil, err)
	}

	reqbody := strings.NewReader(url.Values{
		"key":    {"0123456789abcdef0123456789abcdef"},
		"model":  {"router-ng"},
		"os":     {"shiny new openwrt"},
		"system": {"system-ng"},
	}.Encode())

	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("POST", "/controller/update-info/44ee4fee-1a20-470e-9044-ad9df88a0889", reqbody)
	event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
	event.App = app
	rec := httptest.NewRecorder()
	event.Response = rec

	// Test the update
	err = handleDeviceInfoUpdate(&event)
	assert.Equal(t, nil, err)

	// Check the response
	httpResponse := rec.Result()

	defer httpResponse.Body.Close()
	body, err := io.ReadAll(httpResponse.Body)
	assert.Equal(t, nil, err)
	bodystring := string(body)
	assert.Equal(t, "update-info: success\n", bodystring)

	// Verify the updated record
	record, err := app.FindRecordById("devices", id)
	assert.Equal(t, nil, err)
	assert.Equal(t, "router-ng", record.GetString("model"))
	assert.Equal(t, "shiny new openwrt", record.GetString("os"))
	assert.Equal(t, "system-ng", record.GetString("system"))
	assert.Equal(t, "44ee4fee-1a20-470e-9044-ad9df88a0889", record.GetString("uuid"))
}

func TestHandleDeviceRegistration(t *testing.T) {
	app, _ := tests.NewTestApp()
	setupConfigGenCollections(t, app)
	bindAppHooks(app, "testsecret", true)

	extracted_uuid := "dummy"

	// First registration
	{
		pbID, err := hexToPocketBaseID("0123456789abcdef0123456789abcdef")
		reqbody := strings.NewReader(url.Values{
			"backend":     {"netjsonconfig.OpenWrt"},
			"key":         {"0123456789abcdef0123456789abcdef"},
			"secret":      {"testsecret"},
			"name":        {""},
			"hardware_id": {""},
			"mac_address": {""},
			"model":       {""},
			"os":          {""},
			"system":      {""},
		}.Encode())
		event := core.RequestEvent{}
		event.Request, err = http.NewRequest("POST", "/controller/register/", reqbody)
		event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec

		err = handleDeviceRegistration(&event, "testsecret", true)
		assert.Equal(t, nil, err)

		// Check the response
		httpResponse := rec.Result()

		defer httpResponse.Body.Close()
		body, err := io.ReadAll(httpResponse.Body)
		assert.Equal(t, nil, err)
		bodystring := string(body)
		re := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
		extracted_uuid = re.FindString(bodystring)
		normalized := re.ReplaceAllString(bodystring, "44ee4fee-1a20-470e-9044-ad9df88a0889")

		assert.Equal(t, `registration-result: success
uuid: 44ee4fee-1a20-470e-9044-ad9df88a0889
key: 0123456789abcdef0123456789abcdef
hostname: 
is-new: 1
`, normalized)
		record, err := app.FindRecordById("devices", pbID)
		assert.Equal(t, nil, err)
		assert.Equal(t, true, record.GetBool("enabled"))
		// Regression test for issue #62: the config must actually be generated.
		assert.NotEmpty(t, record.GetString("config"))
	}

	// Reregistration of the same device, ensure enabled flag is not overwritten
	{
		pbID, err := hexToPocketBaseID("0123456789abcdef0123456789abcdef")
		assert.Equal(t, nil, err)
		reqbody := strings.NewReader(url.Values{
			"backend":     {"netjsonconfig.OpenWrt"},
			"key":         {"0123456789abcdef0123456789abcdef"},
			"secret":      {"testsecret"},
			"name":        {""},
			"hardware_id": {""},
			"mac_address": {""},
			"model":       {""},
			"os":          {""},
			"system":      {""},
		}.Encode())
		event := core.RequestEvent{}
		event.Request, err = http.NewRequest("POST", "/controller/register/", reqbody)
		assert.Equal(t, nil, err)
		event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec

		err = handleDeviceRegistration(&event, "testsecret", false)
		assert.Equal(t, nil, err)

		// Check the response
		httpResponse := rec.Result()

		defer httpResponse.Body.Close()
		body, err := io.ReadAll(httpResponse.Body)
		assert.Equal(t, nil, err)
		bodystring := string(body)
		normalized := strings.ReplaceAll(bodystring, extracted_uuid, "44ee4fee-1a20-470e-9044-ad9df88a0889")

		assert.Equal(t, `registration-result: success
uuid: 44ee4fee-1a20-470e-9044-ad9df88a0889
key: 0123456789abcdef0123456789abcdef
hostname: 
is-new: 0
`, normalized)

		record, err := app.FindRecordById("devices", pbID)
		assert.Equal(t, nil, err)
		assert.Equal(t, true, record.GetBool("enabled"))
	}

	// Registration of the another device, set enabled flag to false
	{
		pbID, err := hexToPocketBaseID("ffffffffffffffffffffffffffffffff")
		reqbody := strings.NewReader(url.Values{
			"backend":     {"netjsonconfig.OpenWrt"},
			"key":         {"ffffffffffffffffffffffffffffffff"},
			"secret":      {"testsecret"},
			"name":        {""},
			"hardware_id": {""},
			"mac_address": {""},
			"model":       {""},
			"os":          {""},
			"system":      {""},
		}.Encode())
		event := core.RequestEvent{}
		event.Request, err = http.NewRequest("POST", "/controller/register/", reqbody)
		event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec

		err = handleDeviceRegistration(&event, "testsecret", false)
		assert.Equal(t, nil, err)

		// Check the response
		httpResponse := rec.Result()

		defer httpResponse.Body.Close()
		body, err := io.ReadAll(httpResponse.Body)
		assert.Equal(t, nil, err)
		bodystring := string(body)
		// Replace the regex with a fixed one

		re := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
		new_extracted_uuid := re.FindString(bodystring)
		assert.NotEqual(t, new_extracted_uuid, extracted_uuid)
		normalized := strings.ReplaceAll(bodystring, new_extracted_uuid, "44ee4fee-1a20-470e-9044-ad9df88a0889")

		assert.Equal(t, `registration-result: success
uuid: 44ee4fee-1a20-470e-9044-ad9df88a0889
key: ffffffffffffffffffffffffffffffff
hostname: 
is-new: 1
`, normalized)
		record, err := app.FindRecordById("devices", pbID)
		assert.Equal(t, nil, err)
		assert.Equal(t, false, record.GetBool("enabled"))
	}
}

// hexToPocketBaseID only keeps the leading ~77 of a key's 128 bits, so two
// distinct keys can map to the same PocketBase record id. Registering the
// second key must not be treated as a re-registration of the first device:
// no key match must mean no identity is handed out.
func TestHandleDeviceRegistrationKeyCollisionRejected(t *testing.T) {
	app, _ := tests.NewTestApp()
	setupConfigGenCollections(t, app)
	bindAppHooks(app, "testsecret", true)

	keyA := "11111111111111111111111111111101"
	keyB := "11111111111111111111111111111102"
	idA, err := hexToPocketBaseID(keyA)
	assert.Equal(t, nil, err)
	idB, err := hexToPocketBaseID(keyB)
	assert.Equal(t, nil, err)
	assert.Equal(t, idA, idB, "test keys must collide on the truncated id for this test to be meaningful")

	// Register device A.
	{
		reqbody := strings.NewReader(url.Values{
			"backend": {"netjsonconfig.OpenWrt"},
			"key":     {keyA},
			"secret":  {"testsecret"},
			"name":    {"device-a"},
		}.Encode())
		event := core.RequestEvent{}
		event.Request, err = http.NewRequest("POST", "/controller/register/", reqbody)
		assert.Equal(t, nil, err)
		event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec
		err = handleDeviceRegistration(&event, "testsecret", true)
		assert.Equal(t, nil, err)
		assert.Equal(t, 201, rec.Result().StatusCode)
	}

	// A colliding key from a different device must be rejected, not treated
	// as device A re-registering.
	{
		reqbody := strings.NewReader(url.Values{
			"key":    {keyB},
			"secret": {"testsecret"},
			"name":   {"device-b"},
		}.Encode())
		event := core.RequestEvent{}
		event.Request, err = http.NewRequest("POST", "/controller/register/", reqbody)
		assert.Equal(t, nil, err)
		event.Request.Header.Set("content-type", "application/x-www-form-urlencoded")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec
		err = handleDeviceRegistration(&event, "testsecret", true)
		apiErr, ok := err.(*router.ApiError)
		assert.Equal(t, true, ok)
		assert.Equal(t, 400, apiErr.Status)
	}

	// Device A's record must be untouched.
	record, err := app.FindRecordById("devices", idA)
	assert.Equal(t, nil, err)
	assert.Equal(t, "device-a", record.GetString("name"))
	assert.Equal(t, keyA, record.GetString("key"))
}

// Near-zero keys used to panic in hexToPocketBaseID (base36 text shorter
// than the 15-char slice). They must now produce a stable, left-padded id.
func TestHexToPocketBaseIDShortValue(t *testing.T) {
	id, err := hexToPocketBaseID("00000000000000000000000000000001")
	assert.Equal(t, nil, err)
	assert.Equal(t, "000000000000001", id)
}

// Test that the default VLAN is present
func TestInterfacesConfigDefaultNoVLAN(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	// Add a device
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)
	// VLAN config does not always properly revert, so leave it in place even when disabled
	//	assert.Equal(t, `
	//config interface 'lan'
	//        option device 'br-lan'
	//`, generateInterfacesConfig(app, d1))
	assert.Equal(t, ``, generateInterfacesConfig(app, d1))
}

func TestGeneratePortTaggingConfig(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, vlancollection)

	portsconfig := []PortTaggingConfig{}

	//Test empty
	assert.Equal(t, "", generatePortTaggingConfig(app, portsconfig /*, "u*", "unused"*/))

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err := app.Save(e1) // Saving is not really required
	assert.Equal(t, nil, err)
	portsconfig = []PortTaggingConfig{{Port: "lan1", Mode: "u*"}}

	assert.Equal(t, "        list ports 'lan1:u*'\n", generatePortTaggingConfig(app, portsconfig /*, []*core.Record{e1}, "u*", "unused"*/))

	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "somethindevice2"
	e2.Set("name", "lan2")
	e2.Set("speed", "1000F")
	err = app.Save(e2) // Saving is not really required
	assert.Equal(t, nil, err)

	// Wrong order, expect sorting to maintain a clean config
	portsconfig = []PortTaggingConfig{{Port: "lan2", Mode: "t"}, {Port: "lan1", Mode: "t"}}
	assert.Equal(t, "        list ports 'lan1:t'\n        list ports 'lan2:t'\n", generatePortTaggingConfig(app, portsconfig /*, []*core.Record{e2, e1}, "t", "unused"*/))
}

func TestGetPortTagConfigForVlan(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	_ = setupBridgesCollection(t, app, devicecollection, wificollection, ethernetcollection)
	expandVlanCollection(t, app, vlancollection, devicecollection)

	guest_vlan := core.NewRecord(vlancollection)
	guest_vlan.Set("name", "guest")
	guest_vlan.Set("number", "400")
	err = app.Save(guest_vlan)
	assert.Equal(t, nil, err)

	iot_vlan := core.NewRecord(vlancollection)
	iot_vlan.Set("name", "iot")
	iot_vlan.Set("number", "300")
	err = app.Save(iot_vlan)
	assert.Equal(t, nil, err)

	// Add an LAN vlan with device 2 as gateway
	lan_vlan := core.NewRecord(vlancollection)
	lan_vlan.Set("name", "lan")
	lan_vlan.Set("number", "200")
	err = app.Save(lan_vlan)
	assert.Equal(t, nil, err)

	// Configure a default
	defaultSettings := core.NewRecord(porttaggingcollection)
	defaultSettings.Id = "defaultportcfg1"
	defaultSettings.Set("name", "default")
	defaultSettings.Set("untagged", lan_vlan.Id)
	defaultSettings.Set("trunk", true)

	assert.Equal(t, "u*", getPortTagConfigForVlan(lan_vlan.Id, defaultSettings))
	assert.Equal(t, "t", getPortTagConfigForVlan(guest_vlan.Id, defaultSettings))
	assert.Equal(t, "t", getPortTagConfigForVlan(iot_vlan.Id, defaultSettings))

	defaultSettings.Set("untagged", nil)

	assert.Equal(t, "t", getPortTagConfigForVlan(lan_vlan.Id, defaultSettings))
	assert.Equal(t, "t", getPortTagConfigForVlan(guest_vlan.Id, defaultSettings))
	assert.Equal(t, "t", getPortTagConfigForVlan(iot_vlan.Id, defaultSettings))

	defaultSettings.Set("trunk", false)

	assert.Equal(t, "", getPortTagConfigForVlan(lan_vlan.Id, defaultSettings))
	assert.Equal(t, "", getPortTagConfigForVlan(guest_vlan.Id, defaultSettings))
	assert.Equal(t, "", getPortTagConfigForVlan(iot_vlan.Id, defaultSettings))

	defaultSettings.Set("untagged", guest_vlan.Id)

	assert.Equal(t, "", getPortTagConfigForVlan(lan_vlan.Id, defaultSettings))
	assert.Equal(t, "u*", getPortTagConfigForVlan(guest_vlan.Id, defaultSettings))
	assert.Equal(t, "", getPortTagConfigForVlan(iot_vlan.Id, defaultSettings))

	// Configuration prefers untagged

	defaultSettings.Set("tagged", []string{guest_vlan.Id, iot_vlan.Id, lan_vlan.Id})

	assert.Equal(t, "t", getPortTagConfigForVlan(lan_vlan.Id, defaultSettings))
	assert.Equal(t, "u*", getPortTagConfigForVlan(guest_vlan.Id, defaultSettings))
	assert.Equal(t, "t", getPortTagConfigForVlan(iot_vlan.Id, defaultSettings))
}

func TestHtModeGeneration(t *testing.T) {
	for htmode, want := range map[string]string{
		"HT20":   "Wifi 4",
		"HT40":   "Wifi 4",
		"VHT80":  "Wifi 5",
		"HE160":  "Wifi 6",
		"EHT320": "Wifi 7",
	} {
		name, rank := htModeToWifiGeneration(htmode)
		assert.Equal(t, want, name)
		assert.NotEqual(t, 0, rank)
	}

	// Unrecognised and empty input rank as 0 so they sort below everything.
	for _, htmode := range []string{"", "NOHT", "DMG20"} {
		name, rank := htModeToWifiGeneration(htmode)
		assert.Equal(t, "", name)
		assert.Equal(t, 0, rank)
	}

	// The ranks order the generations.
	_, ht := htModeToWifiGeneration("HT40")
	_, vht := htModeToWifiGeneration("VHT40")
	_, he := htModeToWifiGeneration("HE40")
	_, eht := htModeToWifiGeneration("EHT40")
	assert.True(t, ht < vht && vht < he && he < eht)
}

func TestHighestHtMode(t *testing.T) {
	// Generation wins over width: a narrow HE beats a wide VHT.
	assert.Equal(t, "HE20", highestHtMode([]string{"HT40", "VHT160", "HE20"}))
	// Within a generation the widest wins, regardless of input order.
	assert.Equal(t, "HE160", highestHtMode([]string{"HE160", "HE20", "HE80"}))
	assert.Equal(t, "EHT320", highestHtMode([]string{"EHT20", "EHT320", "EHT80"}))
	// Unrecognised entries are ignored.
	assert.Equal(t, "HT40", highestHtMode([]string{"NOHT", "HT40", "bogus"}))
	// Nothing rankable.
	assert.Equal(t, "", highestHtMode(nil))
	assert.Equal(t, "", highestHtMode([]string{"NOHT"}))
}

func TestSupportedHtModes(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	htcollection := setupRadioHtModesCollection(t, app, devicecollection)

	device := core.NewRecord(devicecollection)
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	band24, _ := htModesForBand("2.4")

	// Nothing reported: the full band list is the effective set.
	modes, ok, err := supportedHtModes(app, device.Id, 0, "2.4")
	assert.Nil(t, err)
	assert.True(t, ok)
	assert.Equal(t, band24, modes)

	// A row with an empty list means "not reported" too.
	h := core.NewRecord(htcollection)
	h.Set("device", device.Id)
	h.Set("radio", 0)
	h.Set("ht_modes", []string{})
	assert.Nil(t, app.Save(h))

	modes, ok, err = supportedHtModes(app, device.Id, 0, "2.4")
	assert.Nil(t, err)
	assert.True(t, ok)
	assert.Equal(t, band24, modes)

	// The advertised list is per-phy: a dual-band phy reports VHT, but VHT is
	// not usable on 2.4 GHz so it must not come back for that band.
	h.Set("ht_modes", []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "HE20", "HE40", "HE80"})
	assert.Nil(t, app.Save(h))

	modes, ok, err = supportedHtModes(app, device.Id, 0, "2.4")
	assert.Nil(t, err)
	assert.True(t, ok)
	assert.Equal(t, []string{"HT20", "HT40", "HE20", "HE40"}, modes)

	// Same row, 5 GHz: the band allows more, so more comes back.
	modes, ok, err = supportedHtModes(app, device.Id, 0, "5")
	assert.Nil(t, err)
	assert.True(t, ok)
	assert.Equal(t, []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "HE20", "HE40", "HE80"}, modes)

	// 6 GHz allows only HE and EHT, so the HT/VHT modes drop out.
	modes, ok, err = supportedHtModes(app, device.Id, 0, "6")
	assert.Nil(t, err)
	assert.True(t, ok)
	assert.Equal(t, []string{"HE20", "HE40", "HE80"}, modes)

	// A Wi-Fi 5 phy advertises nothing 6 GHz allows: the intersection is empty.
	h.Set("ht_modes", []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80"})
	assert.Nil(t, app.Save(h))

	modes, ok, err = supportedHtModes(app, device.Id, 0, "6")
	assert.Nil(t, err)
	assert.True(t, ok)
	assert.Empty(t, modes)

	// Another radio on the same device reported nothing of its own.
	modes, _, err = supportedHtModes(app, device.Id, 1, "2.4")
	assert.Nil(t, err)
	assert.Equal(t, band24, modes)

	// Unknown band.
	_, ok, err = supportedHtModes(app, device.Id, 0, "60")
	assert.Nil(t, err)
	assert.False(t, ok)
}

func TestValidateRadioHtMode(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	htcollection := setupRadioHtModesCollection(t, app, devicecollection)

	device := core.NewRecord(devicecollection)
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	// Representative frequency per band; 900 MHz falls in no known band.
	freq := map[string]int{"2.4": 2412, "5": 5180, "6": 5955, "60": 900}
	validate := func(band string, htmode string) error {
		return validateRadioHtMode(app, device.Id, 0, freq[band], htmode)
	}

	// No radio_ht_modes row: the per-band list is the fallback, so the band
	// rules are still enforced.
	assert.Nil(t, validate("2.4", "HT20"))
	assert.Nil(t, validate("2.4", "HT40"))
	assert.Nil(t, validate("2.4", "HE20"))
	assert.Nil(t, validate("2.4", "HE40"))
	assert.Nil(t, validate("5", "HT20"))
	assert.Nil(t, validate("5", "HT40"))
	assert.Nil(t, validate("5", "VHT20"))
	assert.Nil(t, validate("5", "VHT40"))
	assert.Nil(t, validate("5", "VHT80"))
	assert.Nil(t, validate("5", "VHT160"))
	assert.Nil(t, validate("5", "HE20"))
	assert.Nil(t, validate("5", "HE40"))
	assert.Nil(t, validate("5", "HE80"))
	assert.Nil(t, validate("5", "HE160"))
	assert.Nil(t, validate("6", "HE20"))
	assert.Nil(t, validate("6", "HE40"))
	assert.Nil(t, validate("6", "HE80"))
	assert.Nil(t, validate("6", "HE160"))

	// Invalid combinations, now with a message naming the ceiling for the band.
	err = validate("2.4", "VHT40")
	assert.Contains(t, err.Error(), "VHT40 is not supported by this radio")
	assert.Contains(t, err.Error(), "The highest supported mode is EHT40 (Wifi 7)")
	assert.Error(t, validate("6", "VHT40"))

	// Invalid input.
	assert.Contains(t, validate("60", "HE160").Error(), "Invalid band")
	assert.Error(t, validate("5", "HT1000"))

	// An empty htmode means auto and is always allowed.
	assert.Nil(t, validate("2.4", ""))
	assert.Nil(t, validate("60", ""))

	// Now the radio reports what it can do: HE, topping out at 80 MHz.
	h := core.NewRecord(htcollection)
	h.Set("device", device.Id)
	h.Set("radio", 0)
	h.Set("ht_modes", []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "HE20", "HE40", "HE80"})
	assert.Nil(t, app.Save(h))

	// Advertised mode on a band that allows it.
	assert.Nil(t, validate("5", "HE80"))
	assert.Nil(t, validate("5", "VHT80"))

	// Generation the radio doesn't do at all.
	err = validate("5", "EHT80")
	assert.Contains(t, err.Error(), "EHT80 is not supported by this radio")
	assert.Contains(t, err.Error(), "The highest supported mode is HE80 (Wifi 6)")

	// Generation is supported, only this width is out of reach.
	err = validate("5", "HE160")
	assert.Contains(t, err.Error(), "HE160 is not supported by this radio")
	assert.Contains(t, err.Error(), "The highest supported mode is HE80 (Wifi 6)")

	// Advertised, but not on this band.
	err = validate("2.4", "VHT40")
	assert.Contains(t, err.Error(), "VHT40 is not supported by this radio")
	assert.Contains(t, err.Error(), "The highest supported mode is HE40 (Wifi 6)")

	// A Wi-Fi 5 phy advertises nothing the 6 GHz band allows, so no htmode can
	// be valid there and the message says so rather than naming a ceiling.
	h.Set("ht_modes", []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80"})
	assert.Nil(t, app.Save(h))

	assert.Contains(t, validate("6", "HE80").Error(), "This radio does not support the 6 GHz band")
}

func TestValidateRadio(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)
	freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)
	htcollection := setupRadioHtModesCollection(t, app, devicecollection)

	device := core.NewRecord(devicecollection)
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	// radio 0 advertised 2412 and 5180; nothing reported for radio 1.
	for _, freq := range []int{2412, 5180} {
		f := core.NewRecord(freqcollection)
		f.Set("device", device.Id)
		f.Set("radio", 0)
		f.Set("channel", 1)
		f.Set("frequency", freq)
		assert.Nil(t, app.Save(f))
	}

	r := core.NewRecord(radiocollection)
	r.Set("device", device.Id)
	r.Set("radio", 0)
	r.Set("frequency", 2412)
	r.Set("htmode", "HT40")

	// Advertised frequency with an htmode valid for its band.
	assert.Nil(t, validateRadio(app, r))

	// htmode that doesn't match the (frequency-derived) 2.4 band.
	r.Set("htmode", "VHT40")
	assert.Error(t, validateRadio(app, r))

	// Another advertised frequency, htmode valid for the 5 band.
	r.Set("frequency", 5180)
	assert.Nil(t, validateRadio(app, r))

	// Frequency absent from a non-empty advertised list.
	r.Set("frequency", 5200)
	assert.Error(t, validateRadio(app, r))

	// radio 1 reported no frequencies: validation is skipped (lenient).
	r.Set("radio", 1)
	assert.Nil(t, validateRadio(app, r))

	// An unmappable frequency is rejected even when the radio has advertised
	// nothing yet (radio 1) - the channel/band check runs before the lenient
	// no-rows fallback.
	r.Set("frequency", 5905)
	r.Set("htmode", "")
	err = validateRadio(app, r)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not map to a known channel")

	// Also rejected against radio 0, which does have advertised rows.
	r.Set("radio", 0)
	err = validateRadio(app, r)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not map to a known channel")

	// Flag the 5180 row so 40 MHz is impossible (both directions blocked).
	f5180, err := app.FindFirstRecordByFilter("radio_frequencies",
		"device = {:device} && radio = 0 && frequency = 5180",
		dbx.Params{"device": device.Id})
	assert.Nil(t, err)
	f5180.Set("flags", []string{"no_ht40-", "no_ht40+"})
	assert.Nil(t, app.Save(f5180))

	r.Set("radio", 0)
	r.Set("frequency", 5180)
	// Width forbidden by the channel flags is rejected end-to-end.
	r.Set("htmode", "VHT40")
	assert.Error(t, validateRadio(app, r))
	// A permitted width on the same channel still passes.
	r.Set("htmode", "VHT80")
	assert.Nil(t, validateRadio(app, r))

	// The radio now reports what it supports, topping out at VHT40. The mode
	// that passed on the band list alone is rejected against the hardware.
	h := core.NewRecord(htcollection)
	h.Set("device", device.Id)
	h.Set("radio", 0)
	h.Set("ht_modes", []string{"HT20", "HT40", "VHT20", "VHT40"})
	assert.Nil(t, app.Save(h))

	// The radio tops out at VHT40, but 5180 has both no_ht40 flags set, so VHT40
	// would fail the channel check straight after. The suggested mode has to be
	// one that actually saves, so it drops to VHT20.
	err = validateRadio(app, r)
	assert.Contains(t, err.Error(), "VHT80 is not supported by this radio")
	assert.Contains(t, err.Error(), "The highest supported mode is VHT20 (Wifi 5)")

	// And the mode the message named does pass.
	r.Set("htmode", "VHT20")
	assert.Nil(t, validateRadio(app, r))

	// The band has to be one the radio advertised; 6 GHz was never reported.
	r.Set("band", "6")
	err = validateRadio(app, r)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "This radio does not support the 6 GHz band")

	// An advertised band passes, and so does leaving it empty.
	r.Set("band", "5")
	assert.Nil(t, validateRadio(app, r))
	r.Set("band", "")
	assert.Nil(t, validateRadio(app, r))

	// A band that contradicts the selected frequency is rejected: the record
	// still sits on 5180 MHz.
	r.Set("band", "2.4")
	err = validateRadio(app, r)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "The 2.4 GHz band does not match the selected frequency")

	// Letting the device pick the channel drops the constraint again.
	r.Set("auto_frequency", true)
	assert.Nil(t, validateRadio(app, r))
	r.Set("auto_frequency", false)
	r.Set("band", "")

	// radio 1 advertised nothing, so any band is allowed there - as long as it
	// agrees with the selected frequency (5180 MHz).
	r.Set("radio", 1)
	r.Set("band", "6")
	err = validateRadio(app, r)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "The 6 GHz band does not match the selected frequency")
	r.Set("band", "5")
	assert.Nil(t, validateRadio(app, r))
}

func TestValidateRadioBandFrequency(t *testing.T) {
	// A band matching the frequency it was picked for.
	assert.Nil(t, validateRadioBandFrequency("2.4", false, 2412))
	assert.Nil(t, validateRadioBandFrequency("5", false, 5180))
	assert.Nil(t, validateRadioBandFrequency("6", false, 5955))

	// A band the frequency contradicts, naming the band that was selected.
	err := validateRadioBandFrequency("5", false, 2412)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "The 5 GHz band does not match the selected frequency")
	assert.Error(t, validateRadioBandFrequency("2.4", false, 5955))
	assert.Error(t, validateRadioBandFrequency("6", false, 5180))

	// Auto on either half leaves the pair unconstrained: no band selected, or
	// auto_frequency, where the stored frequency isn't what the radio will use.
	assert.Nil(t, validateRadioBandFrequency("", false, 2412))
	assert.Nil(t, validateRadioBandFrequency("5", true, 2412))
	assert.Nil(t, validateRadioBandFrequency("", true, 2412))

	// No frequency selected yet is auto as well.
	assert.Nil(t, validateRadioBandFrequency("5", false, 0))

	// A frequency that maps to no band is the frequency field's problem
	// (validateRadioFrequency rejects it); the band isn't blamed twice.
	assert.Nil(t, validateRadioBandFrequency("5", false, 1234))

	// 60 GHz has no entry in the band select, but a frequency there still
	// contradicts any band that can be picked.
	err = validateRadioBandFrequency("5", false, 58320)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "The 5 GHz band does not match the selected frequency")
}

func TestValidateRadioBand(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)

	device := core.NewRecord(devicecollection)
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	// radio 0 advertised 2.4 GHz only; nothing reported for radio 1.
	for channel, freq := range map[int]int{1: 2412, 6: 2437} {
		f := core.NewRecord(freqcollection)
		f.Set("device", device.Id)
		f.Set("radio", 0)
		f.Set("channel", channel)
		f.Set("frequency", freq)
		assert.Nil(t, app.Save(f))
	}

	// The advertised band passes.
	assert.Nil(t, validateRadioBand(app, device.Id, 0, "2.4"))

	// A band the radio never advertised is rejected, naming what it does support.
	err = validateRadioBand(app, device.Id, 0, "5")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "This radio does not support the 5 GHz band")
	assert.Contains(t, err.Error(), "supported bands: 2.4 GHz")

	// An empty band is auto and always allowed.
	assert.Nil(t, validateRadioBand(app, device.Id, 0, ""))

	// radio 1 reported no frequencies: any band is allowed (lenient).
	assert.Nil(t, validateRadioBand(app, device.Id, 1, "5"))
	assert.Nil(t, validateRadioBand(app, device.Id, 1, "6"))

	// A dual-band radio accepts either of its bands, and the message lists both.
	for channel, freq := range map[int]int{36: 5180, 52: 5260} {
		f := core.NewRecord(freqcollection)
		f.Set("device", device.Id)
		f.Set("radio", 0)
		f.Set("channel", channel)
		f.Set("frequency", freq)
		assert.Nil(t, app.Save(f))
	}
	assert.Nil(t, validateRadioBand(app, device.Id, 0, "2.4"))
	assert.Nil(t, validateRadioBand(app, device.Id, 0, "5"))
	err = validateRadioBand(app, device.Id, 0, "6")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "supported bands: 2.4, 5 GHz")

	// Frequencies that map to no known band leave the radio unconstrained.
	other := core.NewRecord(devicecollection)
	other.Set("health_status", "healthy")
	assert.Nil(t, app.Save(other))
	f := core.NewRecord(freqcollection)
	f.Set("device", other.Id)
	f.Set("radio", 0)
	f.Set("channel", 1)
	f.Set("frequency", 1234)
	assert.Nil(t, app.Save(f))
	assert.Nil(t, validateRadioBand(app, other.Id, 0, "6"))
}

func TestValidateRadioHtModeFlags(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)

	device := core.NewRecord(devicecollection)
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	// Helper: create a radio_frequencies row with the given flags.
	addFreq := func(frequency int, flags []string) {
		f := core.NewRecord(freqcollection)
		f.Set("device", device.Id)
		f.Set("radio", 0)
		f.Set("channel", 1)
		f.Set("frequency", frequency)
		f.Set("flags", flags)
		assert.Nil(t, app.Save(f))
	}

	// 5180: 40 MHz impossible (both directions blocked).
	addFreq(5180, []string{"no_ht40-", "no_ht40+"})
	// 5200: only one direction blocked, 40 MHz still possible.
	addFreq(5200, []string{"no_ht40+"})
	// 5220: 80 MHz blocked.
	addFreq(5220, []string{"no_80mhz"})
	// 5240: 160 MHz blocked.
	addFreq(5240, []string{"no_160mhz"})

	// Both no_ht40 flags: 40 MHz rejected, narrower/wider widths fine.
	assert.Error(t, validateRadioHtModeFlags(app, device.Id, 0, 5180, "VHT40"))
	assert.Error(t, validateRadioHtModeFlags(app, device.Id, 0, 5180, "HT40"))
	assert.Error(t, validateRadioHtModeFlags(app, device.Id, 0, 5180, "HE40"))
	assert.Nil(t, validateRadioHtModeFlags(app, device.Id, 0, 5180, "VHT20"))
	assert.Nil(t, validateRadioHtModeFlags(app, device.Id, 0, 5180, "VHT80"))

	// Only one direction blocked: 40 MHz still allowed.
	assert.Nil(t, validateRadioHtModeFlags(app, device.Id, 0, 5200, "VHT40"))

	// no_80mhz: 80 MHz rejected, 40 MHz fine.
	assert.Error(t, validateRadioHtModeFlags(app, device.Id, 0, 5220, "VHT80"))
	assert.Error(t, validateRadioHtModeFlags(app, device.Id, 0, 5220, "HE80"))
	assert.Nil(t, validateRadioHtModeFlags(app, device.Id, 0, 5220, "VHT40"))

	// no_160mhz: 160 MHz rejected.
	assert.Error(t, validateRadioHtModeFlags(app, device.Id, 0, 5240, "VHT160"))
	assert.Error(t, validateRadioHtModeFlags(app, device.Id, 0, 5240, "HE160"))

	// No matching row: validation is skipped (lenient).
	assert.Nil(t, validateRadioHtModeFlags(app, device.Id, 0, 9999, "VHT40"))
}

func TestValidateSetting(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	settingscollection := setupSettingsCollection(t, app)

	s := core.NewRecord(settingscollection)
	s.Set("name", "country")
	s.Set("value", "")
	assert.Nil(t, validateSetting(s))

	s.Set("value", "BE")
	assert.Nil(t, validateSetting(s))

	s.Set("value", "XX")
	assert.Error(t, validateSetting(s))

	s.Set("name", "history_retention_days")
	for _, value := range []string{"", "0", "1", "30", "365"} {
		s.Set("value", value)
		assert.Nil(t, validateSetting(s), value)
	}
	for _, value := range []string{"-1", "366", "1000", "abc", "7d"} {
		s.Set("value", value)
		assert.Error(t, validateSetting(s), value)
	}
}

func TestPruneResourceHistory(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	resourcescollection := setupDeviceResourcesCollection(t, app, devicecollection)
	clientcollection := setupClientsCollection(t, app)
	clientresourcescollection := setupClientResourcesCollection(t, app, clientcollection, devicecollection)
	settingscollection := setupSettingsCollection(t, app)

	d := core.NewRecord(devicecollection)
	d.Set("name", "ap1")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))
	c := core.NewRecord(clientcollection)
	c.Set("mac_address", "11:22:33:44:55:66")
	assert.Nil(t, app.Save(c))

	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	for _, age := range []time.Duration{40 * day, 31 * day, 29 * day, 10 * day, 3 * day, 12 * time.Hour, 0} {
		r := core.NewRecord(resourcescollection)
		r.Set("device", d.Id)
		r.Set("time", now.Add(-age))
		assert.Nil(t, app.Save(r))

		cr := core.NewRecord(clientresourcescollection)
		cr.Set("client", c.Id)
		cr.Set("device", d.Id)
		cr.Set("time", now.Add(-age))
		assert.Nil(t, app.Save(cr))
	}
	// the device and client samples are pruned alike
	remaining := func() int {
		samples, err := app.FindAllRecords("device_resources")
		assert.Nil(t, err)
		clientSamples, err := app.FindAllRecords("client_resources")
		assert.Nil(t, err)
		assert.Equal(t, len(samples), len(clientSamples))
		return len(samples)
	}

	setting := core.NewRecord(settingscollection)
	setting.Set("name", "history_retention_days")
	setting.Set("value", "30")
	assert.Nil(t, app.Save(setting))
	assert.Equal(t, 30, historyRetentionDays(app))
	pruneResourceHistory(app, now)
	assert.Equal(t, 5, remaining())

	setting.Set("value", "7")
	assert.Nil(t, app.Save(setting))
	assert.Equal(t, 7, historyRetentionDays(app))
	pruneResourceHistory(app, now)
	assert.Equal(t, 3, remaining())

	setting.Set("value", "1")
	assert.Nil(t, app.Save(setting))
	assert.Equal(t, 1, historyRetentionDays(app))
	pruneResourceHistory(app, now)
	assert.Equal(t, 2, remaining())

	// An invalid value falls back to the default of 0: no history
	setting.Set("value", "abc")
	assert.Nil(t, app.Save(setting))
	assert.Equal(t, 0, historyRetentionDays(app))
	pruneResourceHistory(app, now)
	assert.Equal(t, 0, remaining())

	// As does a missing setting
	assert.Nil(t, app.Delete(setting))
	assert.Equal(t, 0, historyRetentionDays(app))
}

func TestValidateVlan(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)

	v := core.NewRecord(vlancollection)
	v.Set("name", "iot")
	v.Set("number", 300)

	// Empty is allowed, the field is optional.
	assert.Nil(t, validateVlan(v))

	for _, cidr := range []string{"192.168.1.1/24", "172.16.0.1/17", "10.0.0.1/8", "192.168.1.1/32"} {
		v.Set("gateway_ip_config", cidr)
		assert.Nil(t, validateVlan(v), cidr)
	}

	for _, cidr := range []string{
		"192.168.1.1",      // missing prefix
		"not-an-ip",        //
		"192.168.1.1/33",   // prefix out of range
		"192.168.1.999/24", // invalid octet
		"::1/64",           // IPv6
		"10.0.0.0/8",       // network address
		"10.255.255.255/8", // broadcast address
	} {
		v.Set("gateway_ip_config", cidr)
		assert.Error(t, validateVlan(v), cidr)
	}
}

func TestValidateDevice(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	d := core.NewRecord(devicecollection)

	d.Set("name", "router")
	assert.Nil(t, validateDevice(d))

	d.Set("name", "my-device")
	assert.Nil(t, validateDevice(d))

	d.Set("name", "my_device")
	assert.Nil(t, validateDevice(d))

	d.Set("name", "My Device")
	assert.Nil(t, validateDevice(d))

	d.Set("name", "büro") // normalizes to "buro"
	assert.Nil(t, validateDevice(d))

	d.Set("name", "")
	assert.Error(t, validateDevice(d))

	d.Set("name", "---")
	assert.Error(t, validateDevice(d))

	d.Set("name", strings.Repeat("a", 64))
	assert.Error(t, validateDevice(d))
}

func TestIsRandomizedMAC(t *testing.T) {
	// Locally-administered (randomized) MACs: bit 1 of first octet is set.
	// Second nibble of first byte is 2, 6, A, or E.
	randomized := []string{
		"02:00:00:00:00:00",
		"06:aa:bb:cc:dd:ee",
		"2e:1f:3a:4b:5c:6d",
		"a2:b3:c4:d5:e6:f7",
		"ee:ff:00:11:22:33",
	}
	for _, mac := range randomized {
		assert.True(t, isRandomizedMAC(mac), "expected randomized: %s", mac)
	}

	// Globally-assigned MACs: bit 1 of first octet is clear.
	global := []string{
		"00:1A:2B:3C:4D:5E",
		"ac:de:48:00:11:22",
		"f4:db:e6:aa:bb:cc",
		"00:00:0f:01:02:03",
	}
	for _, mac := range global {
		assert.False(t, isRandomizedMAC(mac), "expected global: %s", mac)
	}

	// Invalid input returns false without panicking.
	assert.False(t, isRandomizedMAC(""))
	assert.False(t, isRandomizedMAC("invalid"))
	assert.False(t, isRandomizedMAC("zz:00:00:00:00:00"))
}

func TestLookupVendor(t *testing.T) {
	// Randomized MACs → no vendor lookup
	assert.Equal(t, "randomized", lookupVendor("02:00:00:00:00:00"))
	assert.Equal(t, "randomized", lookupVendor("a2:b3:c4:d5:e6:f7"))

	// Known OUI: 00:00:0F is assigned to NeXT
	vendor := lookupVendor("00:00:0f:01:02:03")
	assert.NotEmpty(t, vendor)

	// Broadcast/unresolvable OUI → empty string
	assert.Equal(t, "", lookupVendor("f0:ff:ff:00:00:00"))
}

func TestValidateWifiUsteer(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)

	newWifi := func(usteer, bss, k bool) *core.Record {
		r := core.NewRecord(wificollection)
		r.Set("ssid", "test")
		r.Set("key", "password")
		r.Set("encryption", "psk2+ccmp")
		r.Set("ieee80211r", true)
		r.Set("usteer", usteer)
		r.Set("ieee80211v_bss_transition", bss)
		r.Set("ieee80211k", k)
		return r
	}

	// usteer disabled — no prerequisites required
	assert.Nil(t, validateWifiUsteer(newWifi(false, false, false)))

	// usteer enabled with both prerequisites — valid
	assert.Nil(t, validateWifiUsteer(newWifi(true, true, true)))

	assertFieldErrors := func(err error, present []string, absent []string) {
		assert.Error(t, err)
		var apiErr *router.ApiError
		assert.True(t, errors.As(err, &apiErr))
		errs, ok := apiErr.RawData().(validation.Errors)
		assert.True(t, ok)
		for _, f := range present {
			assert.Contains(t, errs, f)
		}
		for _, f := range absent {
			assert.NotContains(t, errs, f)
		}
	}

	// usteer enabled but ieee80211v_bss_transition missing — error on that field only
	assertFieldErrors(
		validateWifiUsteer(newWifi(true, false, true)),
		[]string{"ieee80211v_bss_transition"},
		[]string{"ieee80211k"},
	)

	// usteer enabled but ieee80211k missing — error on that field only
	assertFieldErrors(
		validateWifiUsteer(newWifi(true, true, false)),
		[]string{"ieee80211k"},
		[]string{"ieee80211v_bss_transition"},
	)

	// usteer enabled with both prerequisites missing — errors on both fields
	assertFieldErrors(
		validateWifiUsteer(newWifi(true, false, false)),
		[]string{"ieee80211v_bss_transition", "ieee80211k"},
		[]string{},
	)
}

func TestValidateWifiApsBands(t *testing.T) {
	collection := core.NewBaseCollection("wifi_aps")
	collection.Fields.Add(&core.SelectField{
		Name:      "band",
		MaxSelect: 3,
		Values:    []string{"2.4", "5", "6"},
	})

	newWifiAp := func(bands ...string) *core.Record {
		r := core.NewRecord(collection)
		r.Set("band", bands)
		return r
	}

	assertFieldErrors := func(err error, present []string, absent []string) {
		assert.Error(t, err)
		var apiErr *router.ApiError
		assert.True(t, errors.As(err, &apiErr))
		errs, ok := apiErr.RawData().(validation.Errors)
		assert.True(t, ok)
		for _, f := range present {
			assert.Contains(t, errs, f)
		}
		for _, f := range absent {
			assert.NotContains(t, errs, f)
		}
	}

	// No 6 GHz — never an error, regardless of what else is selected.
	assert.Nil(t, validateWifiApsBands(newWifiAp()))
	assert.Nil(t, validateWifiApsBands(newWifiAp("2.4")))
	assert.Nil(t, validateWifiApsBands(newWifiAp("5")))
	assert.Nil(t, validateWifiApsBands(newWifiAp("2.4", "5")))

	// 6 GHz backed by 2.4 or 5 (in either order) — valid.
	assert.Nil(t, validateWifiApsBands(newWifiAp("6", "5")))
	assert.Nil(t, validateWifiApsBands(newWifiAp("5", "6")))
	assert.Nil(t, validateWifiApsBands(newWifiAp("6", "2.4")))
	assert.Nil(t, validateWifiApsBands(newWifiAp("2.4", "5", "6")))

	// 6 GHz alone — rejected, error on "band" only.
	assertFieldErrors(
		validateWifiApsBands(newWifiAp("6")),
		[]string{"band"},
		[]string{},
	)
}

// Test making a full map with the port tagging config
func TestGenerateFullTaggingMap(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, wificollection, ethernetcollection)
	expandVlanCollection(t, app, vlancollection, devicecollection)

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindeveth1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err := app.Save(e1) // Saving is not really required
	assert.Equal(t, nil, err)

	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "somethindeveth2"
	e2.Set("name", "lan2")
	e2.Set("speed", "1000F")
	err = app.Save(e2) // Saving is not really required
	assert.Equal(t, nil, err)

	e3 := core.NewRecord(ethernetcollection)
	e3.Id = "somethindeveth3"
	e3.Set("name", "lan3")
	e3.Set("speed", "1000F")
	err = app.Save(e3) // Saving is not really required
	assert.Equal(t, nil, err)

	iot_vlan := core.NewRecord(vlancollection)
	iot_vlan.Id = "zzzzziotvlan300"
	iot_vlan.Set("name", "iot")
	iot_vlan.Set("number", "300")
	err = app.Save(iot_vlan)
	assert.Equal(t, nil, err)

	// Add an LAN vlan with device 2 as gateway
	lan_vlan := core.NewRecord(vlancollection)
	lan_vlan.Id = "zzzzzlanvlan200"
	lan_vlan.Set("name", "lan")
	lan_vlan.Set("number", "200")
	err = app.Save(lan_vlan)
	assert.Equal(t, nil, err)

	b1 := core.NewRecord(bridgecollection)
	err = app.Save(b1) // Saving is not really required
	assert.Equal(t, nil, err)

	{ // No custom config
		tagmap := generateFullTaggingMap(app, []*core.Record{e1, e2, e3}, []*core.Record{iot_vlan, lan_vlan})
		expected := map[string][]PortTaggingConfig{
			"zzzzzlanvlan200": {
				{Port: "lan1", Mode: "u*"},
				{Port: "lan2", Mode: "u*"},
				{Port: "lan3", Mode: "u*"},
			},
			"zzzzziotvlan300": {
				{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "t"},
			},
		}
		assert.Equal(t, expected, tagmap)
	}

	// Set lan3 to iot untagged only
	iot_only_config := core.NewRecord(porttaggingcollection)
	iot_only_config.Id = "somethinconfig1"
	iot_only_config.Set("name", "iot_only")
	iot_only_config.Set("untagged", iot_vlan.Id)
	err = app.Save(iot_only_config)
	assert.Equal(t, nil, err)

	e3.Set("config", iot_only_config.Id)
	err = app.Save(e3)
	assert.Nil(t, err)

	tagmap := generateFullTaggingMap(app, []*core.Record{e1, e2, e3}, []*core.Record{iot_vlan, lan_vlan})
	expected := map[string][]PortTaggingConfig{
		"zzzzzlanvlan200": {
			{Port: "lan1", Mode: "u*"},
			{Port: "lan2", Mode: "u*"},
			{Port: "lan3", Mode: ""},
		},
		"zzzzziotvlan300": {
			{Port: "lan1", Mode: "t"},
			{Port: "lan2", Mode: "t"},
			{Port: "lan3", Mode: "u*"},
		},
	}
	assert.Equal(t, expected, tagmap)

	// Enable trunk
	iot_only_config.Set("trunk", true)
	err = app.Save(iot_only_config)
	assert.Equal(t, nil, err)

	{
		tagmap := generateFullTaggingMap(app, []*core.Record{e1, e2, e3}, []*core.Record{iot_vlan, lan_vlan})
		expected := map[string][]PortTaggingConfig{
			"zzzzzlanvlan200": {
				{Port: "lan1", Mode: "u*"},
				{Port: "lan2", Mode: "u*"},
				{Port: "lan3", Mode: "t"},
			},
			"zzzzziotvlan300": {
				{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "u*"},
			},
		}
		assert.Equal(t, expected, tagmap)
	}

	// Add an extra guest VLAN
	guest_vlan := core.NewRecord(vlancollection)
	guest_vlan.Id = "zzzguestvlan400"
	guest_vlan.Set("name", "guest")
	guest_vlan.Set("number", "400")
	err = app.Save(guest_vlan)
	assert.Equal(t, nil, err)
	{
		tagmap := generateFullTaggingMap(app, []*core.Record{e1, e2, e3}, []*core.Record{iot_vlan, lan_vlan, guest_vlan})
		expected := map[string][]PortTaggingConfig{
			"zzzzzlanvlan200": {
				{Port: "lan1", Mode: "u*"},
				{Port: "lan2", Mode: "u*"},
				{Port: "lan3", Mode: "t"},
			},
			"zzzzziotvlan300": {
				{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "u*"},
			},
			"zzzguestvlan400": {
				{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "t"},
			},
		}
		assert.Equal(t, expected, tagmap)
	}

	// Add disabled lan4 port

	disabled_config := core.NewRecord(porttaggingcollection)
	disabled_config.Id = "somethinconfig2"
	disabled_config.Set("name", "disabled")
	err = app.Save(disabled_config)
	assert.Equal(t, nil, err)

	e4 := core.NewRecord(ethernetcollection)
	e4.Id = "somethindeveth4"
	e4.Set("name", "lan4")
	e4.Set("speed", "1000F")
	e4.Set("config", disabled_config.Id)
	err = app.Save(e4)
	assert.Nil(t, err)

	{
		tagmap := generateFullTaggingMap(app, []*core.Record{e1, e2, e3, e4}, []*core.Record{iot_vlan, lan_vlan, guest_vlan})
		expected := map[string][]PortTaggingConfig{
			"zzzzzlanvlan200": {
				{Port: "lan1", Mode: "u*"},
				{Port: "lan2", Mode: "u*"},
				{Port: "lan3", Mode: "t"},
				{Port: "lan4", Mode: ""},
			},
			"zzzzziotvlan300": {
				{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "u*"},
				{Port: "lan4", Mode: ""},
			},
			"zzzguestvlan400": {
				{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "t"},
				{Port: "lan4", Mode: ""},
			},
		}
		assert.Equal(t, expected, tagmap)
	}

	// Switch lan4 to the iot config
	e4.Set("config", iot_only_config.Id)
	err = app.Save(e4)
	assert.Nil(t, err)

	{
		tagmap := generateFullTaggingMap(app, []*core.Record{ /*e1, e2, e3, */ e4}, []*core.Record{iot_vlan, lan_vlan, guest_vlan})
		expected := map[string][]PortTaggingConfig{
			"zzzzzlanvlan200": {
				/*{Port: "lan1", Mode: "u*"},
				{Port: "lan2", Mode: "u*"},
				{Port: "lan3", Mode: "t"},*/
				{Port: "lan4", Mode: "t"},
			},
			"zzzzziotvlan300": {
				/*{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "u*"},*/
				{Port: "lan4", Mode: "u*"},
			},
			"zzzguestvlan400": {
				/*{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "t"},*/
				{Port: "lan4", Mode: "t"},
			},
		}
		assert.Equal(t, expected, tagmap)
	}

	// Verify that the tagging prioritizes untagged
	guest_untagged_config := core.NewRecord(porttaggingcollection)
	guest_untagged_config.Id = "somethinconfig3"
	guest_untagged_config.Set("name", "untagged_guest")
	guest_untagged_config.Set("untagged", guest_vlan.Id)
	guest_untagged_config.Set("tagged", []string{guest_vlan.Id})
	err = app.Save(guest_untagged_config)
	assert.Equal(t, nil, err)

	// Switch lan4 to the iot config
	e4.Set("config", guest_untagged_config.Id)
	err = app.Save(e4)
	assert.Nil(t, err)

	{
		tagmap := generateFullTaggingMap(app, []*core.Record{ /*e1, e2, e3, */ e4}, []*core.Record{iot_vlan, lan_vlan, guest_vlan})
		expected := map[string][]PortTaggingConfig{
			"zzzzzlanvlan200": {
				/*{Port: "lan1", Mode: "u*"},
				{Port: "lan2", Mode: "u*"},
				{Port: "lan3", Mode: "t"},*/
				{Port: "lan4", Mode: ""},
			},
			"zzzzziotvlan300": {
				/*{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "u*"},*/
				{Port: "lan4", Mode: ""},
			},
			"zzzguestvlan400": {
				/*{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "t"},*/
				{Port: "lan4", Mode: "u*"},
			},
		}
		assert.Equal(t, expected, tagmap)
	}

	guest_untagged_config.Set("+tagged", []string{iot_vlan.Id, lan_vlan.Id})
	err = app.Save(guest_untagged_config)
	assert.Equal(t, nil, err)

	{
		tagmap := generateFullTaggingMap(app, []*core.Record{ /*e1, e2, e3, */ e4}, []*core.Record{iot_vlan, lan_vlan, guest_vlan})
		expected := map[string][]PortTaggingConfig{
			"zzzzzlanvlan200": {
				/*{Port: "lan1", Mode: "u*"},
				{Port: "lan2", Mode: "u*"},
				{Port: "lan3", Mode: "t"},*/
				{Port: "lan4", Mode: "t"},
			},
			"zzzzziotvlan300": {
				/*{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "u*"},*/
				{Port: "lan4", Mode: "t"},
			},
			"zzzguestvlan400": {
				/*{Port: "lan1", Mode: "t"},
				{Port: "lan2", Mode: "t"},
				{Port: "lan3", Mode: "t"},*/
				{Port: "lan4", Mode: "u*"},
			},
		}
		assert.Equal(t, expected, tagmap)
	}

}

func TestGenerateInterfaceVlanConfigInt(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, wificollection, ethernetcollection)

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err := app.Save(e1) // Saving is not really required
	assert.Equal(t, nil, err)

	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "somethindevice2"
	e2.Set("name", "lan2")
	e2.Set("speed", "1000F")
	err = app.Save(e2) // Saving is not really required
	assert.Equal(t, nil, err)

	b1 := core.NewRecord(bridgecollection)
	err = app.Save(b1) // Saving is not really required
	assert.Equal(t, nil, err)

	configMap := make([]PortTaggingConfig, 0)

	// Test empty (maybe don't configure it in this case?)
	assert.Equal(t, `
config interface 'iot'
        option device 'br-lan.123'
        option proto 'none'

config bridge-vlan 'bridge_vlan_123'
        option device 'br-lan'
        option vlan '123'
`, generateInterfaceVlanConfigInt(app, b1, "iot", 123, "", configMap))

	// Common config with two ethernet ports on this bridge
	b1.Set("ethernet", []string{e1.Id, e2.Id})
	err = app.Save(b1)
	assert.Equal(t, nil, err)

	// lan3 should be ignored
	configMap = []PortTaggingConfig{{Port: "lan1", Mode: "t"}, {Port: "lan2", Mode: "t"}, {Port: "lan3", Mode: ""}}

	assert.Equal(t, `
config interface 'iot'
        option device 'br-lan.456'
        option proto 'none'

config bridge-vlan 'bridge_vlan_456'
        option device 'br-lan'
        option vlan '456'
        list ports 'lan1:t'
        list ports 'lan2:t'
`, generateInterfaceVlanConfigInt(app, b1, "iot", 456, "", configMap))

	configMap = []PortTaggingConfig{{Port: "lan1", Mode: "u*"}, {Port: "lan2", Mode: "u*"}}

	// lan should be untagged
	assert.Equal(t, `
config interface 'lan'
        option device 'br-lan.4000'

config bridge-vlan 'bridge_vlan_4000'
        option device 'br-lan'
        option vlan '4000'
        list ports 'lan1:u*'
        list ports 'lan2:u*'
`, generateInterfaceVlanConfigInt(app, b1, "lan", 4000, "", configMap))

	// Don't generate configs with invalid vlan ids
	assert.Equal(t, "", generateInterfaceVlanConfigInt(app, b1, "iot", -1, "", configMap))
	assert.Equal(t, "", generateInterfaceVlanConfigInt(app, b1, "iot", 0, "", configMap))
	assert.Equal(t, "", generateInterfaceVlanConfigInt(app, b1, "iot", 4095, "", configMap))
	assert.Equal(t, "", generateInterfaceVlanConfigInt(app, b1, "iot", 100000, "", configMap))

	// Don't generate configs with empty vlan name
	assert.Equal(t, "", generateInterfaceVlanConfigInt(app, b1, "", 100, "", configMap))
}

func TestGenerateInterfaceVlanConfigIntWithCIDR(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, wificollection, ethernetcollection)

	emptyMap := make([]PortTaggingConfig, 0)

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err := app.Save(e1) // Saving is not really required
	assert.Equal(t, nil, err)

	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "somethindevice2"
	e2.Set("name", "lan2")
	e2.Set("speed", "1000F")
	err = app.Save(e2) // Saving is not really required
	assert.Equal(t, nil, err)

	b1 := core.NewRecord(bridgecollection)
	err = app.Save(b1) // Saving is not really required
	assert.Equal(t, nil, err)
	assert.Equal(t, `
config interface 'guest'
        option device 'br-lan.100'
        option proto 'static'
        option ipaddr '192.168.1.1'
        option netmask '255.255.255.0'

config bridge-vlan 'bridge_vlan_100'
        option device 'br-lan'
        option vlan '100'
`, generateInterfaceVlanConfigInt(app, b1, "guest", 100, "192.168.1.1/24", emptyMap))
	assert.Equal(t, `
config interface 'iot'
        option device 'br-lan.100'
        option proto 'static'
        option ipaddr '10.11.12.13'
        option netmask '255.255.128.0'

config bridge-vlan 'bridge_vlan_100'
        option device 'br-lan'
        option vlan '100'
`, generateInterfaceVlanConfigInt(app, b1, "iot", 100, "10.11.12.13/17", emptyMap))

	assert.Equal(t, `
config interface 'lan'
        option device 'br-lan.100'

config bridge-vlan 'bridge_vlan_100'
        option device 'br-lan'
        option vlan '100'
`, generateInterfaceVlanConfigInt(app, b1, "lan", 100, "10.11.12.13/17", emptyMap), "lan network should never be reconfigured")
}

func TestGenerateInterfaceVlanConfigForGateway(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, wificollection, ethernetcollection)
	expandVlanCollection(t, app, vlancollection, devicecollection)

	b1 := core.NewRecord(bridgecollection)
	err := app.Save(b1) // Saving is not really required
	assert.Equal(t, nil, err)

	// Add two devices
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("apply", []string{"vlan"})
	d1.Set("ip_address", "8.8.8.8")
	err = app.Save(d1)
	assert.Equal(t, nil, err)

	// Add two devices
	d2 := core.NewRecord(devicecollection)
	d2.Id = "somethindevice2"
	d2.Set("name", "the_device2")
	d2.Set("health_status", "healthy")
	d2.Set("apply", []string{"vlan"})
	d2.Set("ip_address", "8.8.8.9")
	err = app.Save(d2)
	assert.Equal(t, nil, err)

	// Add an IOT vlan with device 2 as gateway
	iot_vlan := core.NewRecord(vlancollection)
	iot_vlan.Set("name", "iot")
	iot_vlan.Set("number", "300")
	iot_vlan.Set("gateway_ip_config", "172.16.0.1/17")
	iot_vlan.Set("gateway", "somethindevice2")
	err = app.Save(iot_vlan)
	assert.Equal(t, nil, err)

	// Add an LAN vlan with device 2 as gateway
	lan_vlan := core.NewRecord(vlancollection)
	lan_vlan.Set("name", "lan")
	lan_vlan.Set("number", "200")
	lan_vlan.Set("gateway_ip_config", "192.168.1.1/24") //Should be ignored
	lan_vlan.Set("gateway", "somethindevice2")          // Should be ignored
	err = app.Save(lan_vlan)
	assert.Equal(t, nil, err)

	emptymap := make([]PortTaggingConfig, 0)

	assert.Equal(t, `
config interface 'iot'
        option device 'br-lan.300'
        option proto 'none'

config bridge-vlan 'bridge_vlan_300'
        option device 'br-lan'
        option vlan '300'
`, generateInterfaceVlanConfig(app, d1, b1, iot_vlan, emptymap), "device1 should have proto=none")
	assert.Equal(t, `
config interface 'iot'
        option device 'br-lan.300'
        option proto 'static'
        option ipaddr '172.16.0.1'
        option netmask '255.255.128.0'

config bridge-vlan 'bridge_vlan_300'
        option device 'br-lan'
        option vlan '300'
`, generateInterfaceVlanConfig(app, d2, b1, iot_vlan, emptymap), "device2 should have proto=static")

	assert.Equal(t, `
config interface 'lan'
        option device 'br-lan.200'

config bridge-vlan 'bridge_vlan_200'
        option device 'br-lan'
        option vlan '200'
`, generateInterfaceVlanConfig(app, d1, b1, lan_vlan, emptymap), "device1 should have no proto on lan")
	assert.Equal(t, `
config interface 'lan'
        option device 'br-lan.200'

config bridge-vlan 'bridge_vlan_200'
        option device 'br-lan'
        option vlan '200'
`, generateInterfaceVlanConfig(app, d2, b1, lan_vlan, emptymap), "device2 should have no proto on lan")

}

// Test that the default VLAN is present
func TestInterfacesConfigDefaultVLAN(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, wificollection, ethernetcollection)
	expandVlanCollection(t, app, vlancollection, devicecollection)

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err := app.Save(e1) // Saving is not really required
	assert.Equal(t, nil, err)

	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "somethindevice2"
	e2.Set("name", "lan2")
	e2.Set("speed", "1000F")
	err = app.Save(e2) // Saving is not really required
	assert.Equal(t, nil, err)

	// Add a device
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("apply", []string{"vlan"})
	d1.Set("ip_address", "8.8.8.8")
	err = app.Save(d1)
	assert.Equal(t, nil, err)

	lan := core.NewRecord(vlancollection)
	lan.Set("name", "lan")
	lan.Set("number", "100")
	err = app.Save(lan)
	assert.Equal(t, nil, err)

	// Configure a bridge for this device
	b1 := core.NewRecord(bridgecollection)
	b1.Set("device", d1.Id)
	b1.Set("name", "br-lan")
	b1.Set("ethernet", []string{e1.Id, e2.Id})
	err = app.Save(b1) // Saving is not really required
	assert.Equal(t, nil, err)

	assert.Equal(t, `
config interface 'lan'
        option device 'br-lan.100'

config bridge-vlan 'bridge_vlan_100'
        option device 'br-lan'
        option vlan '100'
        list ports 'lan1:u*'
        list ports 'lan2:u*'
`, generateInterfacesConfig(app, d1))
}

func TestGenerateDhcpConfigForDevice(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Equal(t, nil, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, wificollection, ethernetcollection)
	expandVlanCollection(t, app, vlancollection, devicecollection)

	b1 := core.NewRecord(bridgecollection)
	err = app.Save(b1) // Saving is not really required
	assert.Equal(t, nil, err)

	// Add two devices
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("apply", []string{"vlan"})
	d1.Set("ip_address", "8.8.8.8")
	err = app.Save(d1)
	assert.Equal(t, nil, err)

	// Add two devices
	d2 := core.NewRecord(devicecollection)
	d2.Id = "somethindevice2"
	d2.Set("name", "the_device2")
	d2.Set("health_status", "healthy")
	d2.Set("apply", []string{"vlan"})
	d2.Set("ip_address", "8.8.8.9")
	err = app.Save(d2)
	assert.Equal(t, nil, err)

	// Add an IOT vlan with device 2 as gateway
	iot_vlan := core.NewRecord(vlancollection)
	iot_vlan.Set("name", "guest")
	iot_vlan.Set("number", "300")
	iot_vlan.Set("gateway_ip_config", "172.16.0.1/17")
	iot_vlan.Set("gateway", "somethindevice2")
	err = app.Save(iot_vlan)
	assert.Equal(t, nil, err)

	// Add an LAN vlan with device 2 as gateway, should be ignored
	lan_vlan := core.NewRecord(vlancollection)
	lan_vlan.Set("name", "lan")
	lan_vlan.Set("number", "200")
	lan_vlan.Set("gateway_ip_config", "192.168.1.1/24")
	lan_vlan.Set("gateway", "somethindevice2")
	err = app.Save(lan_vlan)
	assert.Equal(t, nil, err)
	assert.Equal(t, ``, generateDhcpConfig(app, d1), "No DHCP config on a non-gateway device")
	assert.Equal(t, `
config dhcp 'guest'
        option interface 'guest'
        option start '100'
        option limit '150'
        option leasetime '12h'
`, generateDhcpConfig(app, d2))
	// Test some corner case with the internal function
	assert.Equal(t, ``, generateDhcpConfigForDeviceVLAN("", 24))
	assert.Equal(t, ``, generateDhcpConfigForDeviceVLAN("lan", 24))
	assert.Equal(t, ``, generateDhcpConfigForDeviceVLAN("wan", 24))
	assert.Equal(t, `
config dhcp 'dmz'
        option interface 'dmz'
        option start '100'
        option limit '150'
        option leasetime '12h'
`, generateDhcpConfigForDeviceVLAN("dmz", 24))
	// Test non-"/24" subnets
	assert.Equal(t, `
config dhcp 'guest'
        option interface 'guest'
        option start '100'
        option limit '150'
        option leasetime '12h'
`, generateDhcpConfigForDeviceVLAN("guest", 23))
	assert.Equal(t, ``, generateDhcpConfigForDeviceVLAN("guest", 25))
}

func TestGenerateStaticDhcpReservations(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	reservationcollection := setupDhcpReservationCollection(t, app, devicecollection)

	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "router-one")
	d1.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d1))

	d2 := core.NewRecord(devicecollection)
	d2.Id = "somethindevice2"
	d2.Set("name", "router-two")
	d2.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d2))

	shared := core.NewRecord(reservationcollection)
	shared.Id = "aaaaabbbbbccccc"
	shared.Set("hostname", "NAS-Server")
	shared.Set("mac_address", "aa:bb:cc:dd:ee:ff")
	shared.Set("ip_address", "192.168.10.20")
	shared.Set("dhcp_server", []string{d1.Id, d2.Id})
	assert.Nil(t, validateDhcpReservation(shared))
	assert.Nil(t, app.Save(shared))

	secondRouterOnly := core.NewRecord(reservationcollection)
	secondRouterOnly.Id = "dddddeeeeefffff"
	secondRouterOnly.Set("hostname", "printer")
	secondRouterOnly.Set("mac_address", "02:11:22:33:44:55")
	secondRouterOnly.Set("ip_address", "192.168.10.30")
	secondRouterOnly.Set("dhcp_server", []string{d2.Id})
	assert.Nil(t, validateDhcpReservation(secondRouterOnly))
	assert.Nil(t, app.Save(secondRouterOnly))

	inactive := core.NewRecord(reservationcollection)
	inactive.Id = "ggggghhhhhiiiii"
	inactive.Set("hostname", "inactive-host")
	inactive.Set("mac_address", "02:11:22:33:44:66")
	inactive.Set("ip_address", "192.168.10.40")
	assert.Nil(t, validateDhcpReservation(inactive))
	assert.Nil(t, app.Save(inactive))

	noIP := core.NewRecord(reservationcollection)
	noIP.Id = "jjjjjkkkkklllll"
	noIP.Set("hostname", "laptop")
	noIP.Set("mac_address", "02:11:22:33:44:77")
	noIP.Set("ip_address", "")
	noIP.Set("dhcp_server", []string{d1.Id})
	assert.Nil(t, validateDhcpReservation(noIP))
	assert.Nil(t, app.Save(noIP))

	assert.Equal(t, `
config host 'opensoho_jjjjjkkkkklllll'
        option name 'laptop'
        list mac '02:11:22:33:44:77'

config host 'opensoho_aaaaabbbbbccccc'
        option name 'nas-server'
        list mac 'AA:BB:CC:DD:EE:FF'
        option ip '192.168.10.20'
`, generateStaticDhcpReservations(app, d1))

	assert.Equal(t, `
config host 'opensoho_aaaaabbbbbccccc'
        option name 'nas-server'
        list mac 'AA:BB:CC:DD:EE:FF'
        option ip '192.168.10.20'

config host 'opensoho_dddddeeeeefffff'
        option name 'printer'
        list mac '02:11:22:33:44:55'
        option ip '192.168.10.30'
`, generateStaticDhcpReservations(app, d2))
}

func TestValidateDhcpReservation(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	reservationcollection := setupDhcpReservationCollection(t, app, devicecollection)

	valid := core.NewRecord(reservationcollection)
	valid.Set("hostname", "NAS-01")
	valid.Set("mac_address", "aa:bb:cc:dd:ee:ff")
	valid.Set("ip_address", "192.168.1.10")
	assert.Nil(t, validateDhcpReservation(valid))
	assert.Equal(t, "nas-01", valid.GetString("hostname"))
	assert.Equal(t, "AA:BB:CC:DD:EE:FF", valid.GetString("mac_address"))
	assert.Equal(t, "192.168.1.10", valid.GetString("ip_address"))

	withoutIP := core.NewRecord(reservationcollection)
	withoutIP.Set("hostname", "laptop")
	withoutIP.Set("mac_address", "02:11:22:33:44:55")
	withoutIP.Set("ip_address", "")
	assert.Nil(t, validateDhcpReservation(withoutIP))
	assert.Equal(t, "", withoutIP.GetString("ip_address"))

	// An IP address surrounded by whitespace is trimmed and accepted.
	surrounded := core.NewRecord(reservationcollection)
	surrounded.Set("hostname", "laptop")
	surrounded.Set("mac_address", "02:11:22:33:44:55")
	surrounded.Set("ip_address", " \t192.168.1.20  ")
	assert.Nil(t, validateDhcpReservation(surrounded))
	assert.Equal(t, "192.168.1.20", surrounded.GetString("ip_address"))

	// Only an empty IP address means "no IP"; a whitespace-only one is
	// rejected, on the ip_address field only.
	for _, ip := range []string{" ", "  \t "} {
		t.Run("ip_address/blank/"+strconv.Quote(ip), func(t *testing.T) {
			record := core.NewRecord(reservationcollection)
			record.Set("hostname", "laptop")
			record.Set("mac_address", "02:11:22:33:44:55")
			record.Set("ip_address", ip)
			err := validateDhcpReservation(record)
			var errs validation.Errors
			if assert.ErrorAs(t, err, &errs) {
				assert.Contains(t, errs, "ip_address")
				assert.Len(t, errs, 1)
			}
			assert.Equal(t, ip, record.GetString("ip_address"))
		})
	}

	tests := []struct {
		field string
		value string
	}{
		{"hostname", "not a hostname"},
		{"mac_address", "01:00:5E:00:00:01"},
		{"mac_address", "00:00:00:00:00:00"},
		{"ip_address", "::1"},
		{"ip_address", "127.0.0.1"},
		{"ip_address", "255.255.255.255"},
		{"ip_address", "not-an-ip"},
	}
	for _, tc := range tests {
		t.Run(tc.field+"/"+tc.value, func(t *testing.T) {
			record := core.NewRecord(reservationcollection)
			record.Set("hostname", "host")
			record.Set("mac_address", "02:11:22:33:44:55")
			record.Set("ip_address", "192.168.1.10")
			record.Set(tc.field, tc.value)
			assert.Error(t, validateDhcpReservation(record))
		})
	}
}

func TestInterfacesConfig(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	interfacescollection := setupInterfacesCollection(t, app)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	// Add a device
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)

	wan := core.NewRecord(vlancollection)
	wan.Set("name", "wan")
	err = app.Save(wan)
	assert.Equal(t, nil, err)

	lan := core.NewRecord(vlancollection)
	lan.Set("name", "lan")
	lan.Set("number", "1000")
	err = app.Save(lan)
	assert.Equal(t, nil, err)

	guest := core.NewRecord(vlancollection)
	guest.Set("name", "guest")
	guest.Set("number", "7")
	guest.Set("subnet", "10.11.12.13")
	guest.Set("netmask", "255.255.128.0")
	err = app.Save(guest)
	assert.Equal(t, nil, err)

	iot := core.NewRecord(vlancollection)
	iot.Set("name", "iot")
	iot.Set("number", "123")
	iot.Set("subnet", "192.168.1.1")
	iot.Set("netmask", "255.255.255.00")
	err = app.Save(iot)
	assert.Equal(t, nil, err)

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err = app.Save(e1) // Saving is not really required
	assert.Equal(t, nil, err)

	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "somethindevice2"
	e2.Set("name", "lan2")
	e2.Set("speed", "1000F")
	err = app.Save(e2) // Saving is not really required
	assert.Equal(t, nil, err)

	// Configure a bridge for this device
	b1 := core.NewRecord(bridgecollection)
	b1.Set("device", d1.Id)
	b1.Set("name", "br-lan")
	b1.Set("ethernet", []string{e1.Id, e2.Id})
	err = app.Save(b1) // Saving is not really required
	assert.Equal(t, nil, err)

	// VLANs not enabled
	assert.Equal(t, /*`
		config interface 'lan'
		        option device 'br-lan'
		`*/"", generateInterfacesConfig(app, d1))

	// VLANs enabled
	d1.Set("apply", []string{"vlan"})
	err = app.Save(d1)
	assert.Equal(t, nil, err)

	assert.Equal(t, `
config interface 'lan'
        option device 'br-lan.1000'

config bridge-vlan 'bridge_vlan_1000'
        option device 'br-lan'
        option vlan '1000'
        list ports 'lan1:u*'
        list ports 'lan2:u*'

config interface 'guest'
        option device 'br-lan.7'
        option proto 'none'

config bridge-vlan 'bridge_vlan_7'
        option device 'br-lan'
        option vlan '7'
        list ports 'lan1:t'
        list ports 'lan2:t'

config interface 'iot'
        option device 'br-lan.123'
        option proto 'none'

config bridge-vlan 'bridge_vlan_123'
        option device 'br-lan'
        option vlan '123'
        list ports 'lan1:t'
        list ports 'lan2:t'
`, generateInterfacesConfig(app, d1))
}

// Some routers have a bridge called "switch" instead of "br-lan"
// With only one bridge present, it should be used regardless of its name.
func TestInterfacesConfigSwitchFallback(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	interfacescollection := setupInterfacesCollection(t, app)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("apply", []string{"vlan"})
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)

	lan := core.NewRecord(vlancollection)
	lan.Set("name", "lan")
	lan.Set("number", "1000")
	err = app.Save(lan)
	assert.Equal(t, nil, err)

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err = app.Save(e1)
	assert.Equal(t, nil, err)

	// Only a 'switch' bridge exists, no 'br-lan'
	b1 := core.NewRecord(bridgecollection)
	b1.Set("device", d1.Id)
	b1.Set("name", "switch")
	b1.Set("ethernet", []string{e1.Id})
	err = app.Save(b1)
	assert.Equal(t, nil, err)

	assert.Equal(t, `
config interface 'lan'
        option device 'switch.1000'

config bridge-vlan 'bridge_vlan_1000'
        option device 'switch'
        option vlan '1000'
        list ports 'lan1:u*'
`, generateInterfacesConfig(app, d1))
}

// When multiple bridges exist, 'br-lan' should be chosen.
func TestInterfacesConfigMultipleBridgesPicksBrLan(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	interfacescollection := setupInterfacesCollection(t, app)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("apply", []string{"vlan"})
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)

	lan := core.NewRecord(vlancollection)
	lan.Set("name", "lan")
	lan.Set("number", "1000")
	err = app.Save(lan)
	assert.Equal(t, nil, err)

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan1")
	e1.Set("speed", "1000F")
	err = app.Save(e1)
	assert.Equal(t, nil, err)

	// A non-default bridge plus 'br-lan' — br-lan should win.
	bOther := core.NewRecord(bridgecollection)
	bOther.Set("device", d1.Id)
	bOther.Set("name", "br-guest")
	err = app.Save(bOther)
	assert.Equal(t, nil, err)

	bLan := core.NewRecord(bridgecollection)
	bLan.Set("device", d1.Id)
	bLan.Set("name", "br-lan")
	bLan.Set("ethernet", []string{e1.Id})
	err = app.Save(bLan)
	assert.Equal(t, nil, err)

	assert.Equal(t, `
config interface 'lan'
        option device 'br-lan.1000'

config bridge-vlan 'bridge_vlan_1000'
        option device 'br-lan'
        option vlan '1000'
        list ports 'lan1:u*'
`, generateInterfacesConfig(app, d1))
}

// When multiple bridges exist and none is named 'br-lan', no network config
// should be generated.
func TestInterfacesConfigMultipleBridgesNoMatch(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	interfacescollection := setupInterfacesCollection(t, app)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("apply", []string{"vlan"})
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)

	lan := core.NewRecord(vlancollection)
	lan.Set("name", "lan")
	lan.Set("number", "1000")
	err = app.Save(lan)
	assert.Equal(t, nil, err)

	b1 := core.NewRecord(bridgecollection)
	b1.Set("device", d1.Id)
	b1.Set("name", "br-custom1")
	err = app.Save(b1)
	assert.Equal(t, nil, err)

	b2 := core.NewRecord(bridgecollection)
	b2.Set("device", d1.Id)
	b2.Set("name", "br-custom2")
	err = app.Save(b2)
	assert.Equal(t, nil, err)

	assert.Equal(t, ``, generateInterfacesConfig(app, d1))
}

func TestGenerateLldpdConfig(t *testing.T) {
	app, _ := tests.NewTestApp()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	interfacescollection := setupInterfacesCollection(t, app)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	bridgecollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	d1.Set("ip_address", "8.8.8.8")
	err := app.Save(d1)
	assert.Equal(t, nil, err)

	// No bridge -> no lldpd config.
	assert.Equal(t, "", generateLldpdConfig(app, d1))

	e1 := core.NewRecord(ethernetcollection)
	e1.Id = "somethindevice1"
	e1.Set("name", "lan2")
	e1.Set("speed", "1000F")
	err = app.Save(e1)
	assert.Equal(t, nil, err)

	e2 := core.NewRecord(ethernetcollection)
	e2.Id = "somethindevice2"
	e2.Set("name", "lan1")
	e2.Set("speed", "1000F")
	err = app.Save(e2)
	assert.Equal(t, nil, err)

	b1 := core.NewRecord(bridgecollection)
	b1.Set("device", d1.Id)
	b1.Set("name", "br-lan")
	b1.Set("ethernet", []string{e1.Id, e2.Id})
	err = app.Save(b1)
	assert.Equal(t, nil, err)

	// Ports should be sorted
	assert.Equal(t, `
config lldpd 'config'
        option lldp_class '4'
        list interface 'lan1'
        list interface 'lan2'
`, generateLldpdConfig(app, d1))
}

func TestUpdateMonitoring(t *testing.T) {
	json := `
{
  "type": "DeviceMonitoring",
  "general": {
    "local_time": 1000000000,
    "uptime": 2000000,
    "hostname": "OpenWRThostname"
  },
  "interfaces": [
    {
      "mac": "aa:bb:cc:dd:ee:ff",
      "type": "wireless",
      "mtu": 1500,
      "txqueuelen": 1000,
      "name": "phy1-ap0",
      "wireless": {
        "noise": -95,
        "ssid": "OpenWRT",
        "country": "US",
        "clients": [
          {
            "wps": false,
            "wds": false,
            "ht": true,
            "vht": false,
            "wmm": true,
            "aid": 1,
            "assoc": true,
            "bytes": {
              "rx": 1691924,
              "tx": 27379187
            },
            "capabilities": {},
            "mac": "11:22:33:44:55:66",
            "signal": -82,
            "rate": {
              "rx": 4330000,
              "tx": 8670000
            },
            "he": false,
            "rrm": [
              114,
              0,
              0,
              0,
              0
            ],
            "packets": {
              "rx": 6190,
              "tx": 20992
            },
            "airtime": {
              "rx": 557004,
              "tx": 4863610
            },
            "authorized": true,
            "extended_capabilities": [
              4,
              0,
              136,
              128,
              1,
              64,
              0,
              192,
              0,
              0
            ],
            "preauth": false,
            "mbo": false,
            "mfp": false,
            "auth": true
          }
        ],
        "signal": -82,
        "bitrate": 86700,
        "quality_max": 70,
        "quality": 28,
        "channel": 11,
        "tx_power": 22,
        "mode": "access_point",
        "htmode": "HT20",
        "frequency": 2462
      }
    }
  ]
}`
	var err error
	app, _ := tests.NewTestApp()
	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/", strings.NewReader(json))
	assert.Equal(t, err, nil)
	event.Request.SetPathValue("key", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	event.Request.Header.Set("content-type", "application/json")
	event.App = app
	rec := httptest.NewRecorder()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	// Add a device
	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	err = app.Save(d)
	assert.Equal(t, nil, err)

	event.Response = rec

	// Verify the response
	response, report := handleMonitoring(&event, app, d, clientcollection)
	radios := report.radios
	//var apiresponse *router.ApiError
	assert.Equal(t, response, nil)
	assert.NotNil(t, radios)
	httpResponse := rec.Result()
	defer httpResponse.Body.Close()
	body, err := io.ReadAll(httpResponse.Body)
	assert.Equal(t, nil, err)
	assert.Equal(t, 200, httpResponse.StatusCode)
	assert.Equal(t, "", string(body))

	// Verify the client data
	clients, err := app.FindAllRecords("clients2")
	assert.Equal(t, nil, err)
	assert.NotEqual(t, nil, clients)
	assert.Equal(t, 1, len(clients))
	client := clients[0]
	assert.Equal(t, "11:22:33:44:55:66", client.GetString("mac_address"))
	assert.Equal(t, "phy1-ap0", client.GetString("connected_to_hostname"))
	assert.Equal(t, -82, client.GetInt("signal"))
	assert.Equal(t, 2462, client.GetInt("frequency"))
	assert.Equal(t, 11, client.GetInt("channel"))
	assert.NotEqual(t, "", client.GetString("device"))

	// Verify the radio data
	assert.NotEqual(t, nil, radios)
	assert.Equal(t, 1, len(radios))
	fmt.Println(radios)
	radio := radios[1]
	assert.NotEqual(t, nil, radio)
	assert.Equal(t, Radio{Frequency: 2462, Channel: 11, HTmode: "HT20", TxPower: 22}, radio)
}

// TestPruneEthernetPorts covers the rows left behind when a port is renamed or
// stops counting as one - the VLAN interfaces recorded before they were
// filtered out.
func TestPruneEthernetPorts(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)

	device := core.NewRecord(devicecollection)
	device.Set("name", "predator")
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	other := core.NewRecord(devicecollection)
	other.Set("name", "elsewhere")
	other.Set("health_status", "healthy")
	assert.Nil(t, app.Save(other))

	add := func(d *core.Record, name string) {
		r := core.NewRecord(ethernetcollection)
		r.Set("device", d.Id)
		r.Set("name", name)
		assert.Nil(t, app.Save(r))
	}
	for _, n := range []string{"lan1", "lan2", "phy1-ap0-vl100"} {
		add(device, n)
	}
	add(other, "lan1")

	names := func(d *core.Record) []string {
		recs, err := app.FindAllRecords("ethernet", dbx.HashExp{"device": d.Id})
		assert.Nil(t, err)
		out := []string{}
		for _, r := range recs {
			out = append(out, r.GetString("name"))
		}
		return out
	}

	// An empty payload says nothing, so nothing goes.
	pruneEthernetPorts(app, device, map[string]bool{})
	assert.ElementsMatch(t, []string{"lan1", "lan2", "phy1-ap0-vl100"}, names(device))

	pruneEthernetPorts(app, device, map[string]bool{"lan1": true, "lan2": true})
	assert.ElementsMatch(t, []string{"lan1", "lan2"}, names(device))
	// Another device's ports are untouched.
	assert.ElementsMatch(t, []string{"lan1"}, names(other))
}

// A bridge may still reference a port being pruned. The relation does not
// cascade, so the bridge must survive with the id dropped from its list.
func TestPruneEthernetPortsReferencedByBridge(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	interfacescollection := setupInterfacesCollection(t, app)
	bridgescollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	device := core.NewRecord(devicecollection)
	device.Set("name", "predator")
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	keep := core.NewRecord(ethernetcollection)
	keep.Set("device", device.Id)
	keep.Set("name", "lan1")
	assert.Nil(t, app.Save(keep))

	stale := core.NewRecord(ethernetcollection)
	stale.Set("device", device.Id)
	stale.Set("name", "phy1-ap0-vl100")
	assert.Nil(t, app.Save(stale))

	bridge := core.NewRecord(bridgescollection)
	bridge.Set("device", device.Id)
	bridge.Set("name", "br-lan")
	bridge.Set("ethernet", []string{keep.Id, stale.Id})
	assert.Nil(t, app.Save(bridge))

	pruneEthernetPorts(app, device, map[string]bool{"lan1": true})

	records, err := app.FindAllRecords("ethernet", dbx.HashExp{"device": device.Id})
	assert.Nil(t, err)
	if assert.Equal(t, 1, len(records)) {
		assert.Equal(t, "lan1", records[0].GetString("name"))
	}
	bridges, err := app.FindAllRecords("bridges", dbx.HashExp{"device": device.Id})
	assert.Nil(t, err)
	if assert.Equal(t, 1, len(bridges)) {
		assert.Equal(t, []string{keep.Id}, bridges[0].GetStringSlice("ethernet"))
	}
}

// TestHandleBridgeMonitoringSkipsVlanMembers uses predator's real br-lan, which
// lists the per-SSID VLAN interfaces alongside the wireless ones they sit on.
// They must not end up in the bridge's ethernet list.
func TestHandleBridgeMonitoringSkipsVlanMembers(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	interfacescollection := setupInterfacesCollection(t, app)
	bridgescollection := setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	d := core.NewRecord(devicecollection)
	d.Id = "devicewithvlans"
	d.Set("name", "predator")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	eth := core.NewRecord(ethernetcollection)
	eth.Set("device", d.Id)
	eth.Set("name", "lan1")
	assert.Nil(t, app.Save(eth))

	// A VLAN interface that was recorded as a port before it was filtered out
	// must not be picked up either.
	stale := core.NewRecord(ethernetcollection)
	stale.Set("device", d.Id)
	stale.Set("name", "phy0.1-ap0-130")
	assert.Nil(t, app.Save(stale))

	iface := Interface{
		Name: "br-lan",
		BridgeMembers: []string{
			"lan1", "phy0.0-ap0", "phy0.1-ap0",
			"phy0.1-ap0-130", "phy0.2-ap0-4094",
			"phy1-ap0-vl100",
		},
	}
	assert.Nil(t, handleBridgeMonitoring(app, iface, d, bridgescollection, interfacescollection, ethernetcollection))

	records, err := app.FindAllRecords("bridges")
	assert.Nil(t, err)
	if assert.Equal(t, 1, len(records)) {
		assert.Equal(t, []string{eth.Id}, records[0].GetStringSlice("ethernet"))
	}
}

// OpenWRT builds the netdev as "<ap-ifname>-<name>" and the kernel caps it at
// 15. A multi-radio wiphy's AP is "phy0.1-ap0", leaving 4 characters - which is
// what "vl<id>" overflowed, taking the whole AP down.
func TestGenerateHostApdVlanMapNameFitsIfnamsiz(t *testing.T) {
	const maxIfname = 15
	// The longest AP interface name OpenWRT produces.
	const apIfname = "phy0.1-ap0"

	app, _ := tests.NewTestApp()
	defer app.Cleanup()
	vlancollection := setupVlanCollection(t, app)

	vlans := []*core.Record{}
	for _, number := range []int{1, 42, 130, 999, 1000, 4094} {
		v := core.NewRecord(vlancollection)
		v.Set("name", "some_network")
		v.Set("number", number)
		assert.Nil(t, app.Save(v))
		vlans = append(vlans, v)
	}

	for _, line := range strings.Split(generateHostApdVlanMap(vlans), "\n") {
		name, found := strings.CutPrefix(strings.TrimSpace(line), "option name '")
		if !found {
			continue
		}
		name = strings.TrimSuffix(name, "'")
		netdev := apIfname + "-" + name
		assert.LessOrEqual(t, len(netdev), maxIfname, netdev)
	}
}

func TestIsWiredPort(t *testing.T) {
	// Modelled on a real dump: netjson-monitoring labels eth0 "other" because
	// the virtio driver exposes no ethtool link modes, while wg0 is recognised
	// as virtual through its wireguard address.
	payload := []Interface{
		{Name: "wg0", Type: "virtual"},
		{Name: "eth0", Type: "other"},
		{Name: "gre4-tun", Type: "other"},
		{Name: "lan1", Type: "ethernet"},
		{Name: "wan", Type: "ethernet"},
		{Name: "phy0-ap0", Type: "wireless"},
		// Our own VLAN interfaces: "other" and bridged, like eth0, but ports
		// they are not. Both the current naming and the older longer one.
		{Name: "phy0.1-ap0-130", Type: "other"},
		{Name: "phy0-ap0-vl100", Type: "other"},
		{Name: "br-lan", Type: "bridge", BridgeMembers: []string{"eth0", "lan1", "phy0-ap0", "phy0-ap0-vl100", "phy0.1-ap0-130"}},
	}
	members := bridgeMemberNames(payload)
	assert.Equal(t, map[string]bool{"eth0": true, "lan1": true, "phy0-ap0": true, "phy0-ap0-vl100": true, "phy0.1-ap0-130": true}, members)

	expected := map[string]bool{
		"wg0":            false,
		"eth0":           true, // unclassified, but a bridge member: a real port
		"gre4-tun":       false,
		"lan1":           true,
		"wan":            true, // classified, bridged or not
		"phy0-ap0":       false,
		"phy0-ap0-vl100": false,
		"phy0.1-ap0-130": false,
		"br-lan":         false,
	}
	for _, iface := range payload {
		assert.Equal(t, expected[iface.Name], isWiredPort(iface, members), iface.Name)
	}
}

// An ethernet port the agent could not classify (reported as type "other")
// must still be registered and linked to its bridge.
func TestUpdateMonitoringUnclassifiedEthernet(t *testing.T) {
	json := `
{
  "type": "DeviceMonitoring",
  "general": {
    "local_time": 1788874000,
    "uptime": 3897728,
    "hostname": "Wireguard-Server"
  },
  "interfaces": [
    {
      "mac": "00:00:00:00:00:00",
      "type": "virtual",
      "name": "wg0",
      "up": true,
      "addresses": [{"proto": "wireguard", "address": "10.0.24.1", "family": "ipv4", "mask": 24}]
    },
    {
      "mac": "52:54:00:d6:e1:e0",
      "type": "other",
      "name": "eth0",
      "up": true,
      "statistics": {"tx_bytes": 436966721860, "rx_bytes": 436922649778}
    },
    {
      "bridge_members": ["eth0"],
      "type": "bridge",
      "stp": false,
      "name": "br-lan",
      "mac": "52:54:00:d6:e1:e0",
      "up": true,
      "statistics": {"tx_bytes": 436966717000, "rx_bytes": 429694533880}
    }
  ]
}`
	var err error
	app, _ := tests.NewTestApp()
	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/", strings.NewReader(json))
	assert.Equal(t, err, nil)
	event.Request.Header.Set("content-type", "application/json")
	event.App = app
	rec := httptest.NewRecorder()
	event.Response = rec

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	porttaggingcollection := setupPortTaggingCollection(t, app, vlancollection)
	ethernetcollection := setupEthernetCollection(t, app, devicecollection, porttaggingcollection)
	interfacescollection := setupInterfacesCollection(t, app)
	setupBridgesCollection(t, app, devicecollection, interfacescollection, ethernetcollection)

	d := core.NewRecord(devicecollection)
	d.Set("name", "Wireguard-Server")
	d.Set("health_status", "healthy")
	err = app.Save(d)
	assert.Equal(t, nil, err)

	response, _ := handleMonitoring(&event, app, d, clientcollection)
	assert.Equal(t, nil, response)

	// eth0 is registered as a port, wg0 is not
	ethernets, err := app.FindAllRecords("ethernet")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(ethernets))
	assert.Equal(t, "eth0", ethernets[0].GetString("name"))
	assert.Equal(t, d.Id, ethernets[0].GetString("device"))
	// The agent reports no speed for an interface it could not classify
	assert.Equal(t, "", ethernets[0].GetString("speed"))

	// ... and br-lan lists it as a member
	bridges, err := app.FindAllRecords("bridges")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(bridges))
	assert.Equal(t, "br-lan", bridges[0].GetString("name"))
	assert.Equal(t, []string{ethernets[0].Id}, bridges[0].GetStringSlice("ethernet"))
	assert.Equal(t, []string{}, bridges[0].GetStringSlice("wifi"))
}

func TestDecodeMonitoringResources(t *testing.T) {
	payload := `{
  "type": "DeviceMonitoring",
  "resources": {
    "memory": {"total": 1027969024, "shared": 548864, "free": 830447616, "cached": 28909568, "available": 836423680, "buffered": 0},
    "cpus": 3,
    "load": [0.03, 0.08, 0.08],
    "swap": {"free": 0, "total": 0}
  }
}`
	var data MonitoringData
	assert.Nil(t, json.Unmarshal([]byte(payload), &data))
	assert.Equal(t, []float32{0.03, 0.08, 0.08}, data.Resources.Load)
	assert.Equal(t, 3, data.Resources.Cpus)
	assert.Equal(t, Memory{
		Total:     1027969024,
		Free:      830447616,
		Shared:    548864,
		Buffered:  0,
		Available: 836423680,
		Cached:    28909568,
	}, data.Resources.Memory)
	assert.Equal(t, Swap{Total: 0, Free: 0}, data.Resources.Swap)
}

func TestParseAgentTime(t *testing.T) {
	ts, ok := parseAgentTime("23-10-2026_14:05:30.000000")
	assert.True(t, ok)
	assert.Equal(t, time.Date(2026, 10, 23, 14, 5, 30, 0, time.UTC), ts)

	_, ok = parseAgentTime("")
	assert.False(t, ok)
	_, ok = parseAgentTime("2026-10-23T14:05:30Z")
	assert.False(t, ok)
	_, ok = parseAgentTime("garbage")
	assert.False(t, ok)
}

func postResourcesMonitoring(t *testing.T, app core.App, device *core.Record, clientcollection *core.Collection, query string, body string) {
	event := core.RequestEvent{}
	var err error
	event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/?"+query, strings.NewReader(body))
	assert.Nil(t, err)
	event.Request.Header.Set("content-type", "application/json")
	event.App = app
	event.Response = httptest.NewRecorder()
	response, _ := handleMonitoring(&event, app, device, clientcollection)
	assert.Nil(t, response)
}

func TestHandleMonitoringStoresHostname(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	d := core.NewRecord(devicecollection)
	d.Set("name", "Keuken AP")
	d.Set("health_status", "healthy")
	d.Set("config_status", "modified")
	assert.Nil(t, app.Save(d))

	body := func(hostname string) string {
		return `{"type": "DeviceMonitoring", "interfaces": [], "general": {"hostname": "` + hostname + `"}}`
	}
	stored := func() string {
		r, err := app.FindRecordById("devices", d.Id)
		assert.Nil(t, err)
		return r.GetString("name")
	}

	// The config isn't applied yet, the device still has its own hostname
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", body("OpenWrt"))
	assert.Equal(t, "Keuken AP", stored())

	d.Set("config_status", "applied")
	assert.Nil(t, app.Save(d))

	// A replayed report may predate the current hostname
	postResourcesMonitoring(t, app, d, clientcollection, "time=01-10-2026_08:00:00.000000", body("OpenWrt"))
	assert.Equal(t, "Keuken AP", stored())

	// The hostname we configured keeps the name as the user wrote it
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", body("Keuken-AP"))
	assert.Equal(t, "Keuken AP", stored())

	// A report without a hostname keeps the name
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", `{"type": "DeviceMonitoring", "interfaces": []}`)
	assert.Equal(t, "Keuken AP", stored())

	// A hostname changed on the device becomes the name
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", body("garage"))
	assert.Equal(t, "garage", stored())
}

func TestHandleMonitoringStoresResourceSamples(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupDeviceResourcesCollection(t, app, devicecollection)
	enableHistory(t, app, 1)

	d := core.NewRecord(devicecollection)
	d.Set("name", "ap1")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	body := `{"type": "DeviceMonitoring", "interfaces": [], "general": {"local_time": 1790795592, "uptime": 2359397}, "resources": {
  "memory": {"total": 1000, "free": 400, "cached": 100, "available": 600, "buffered": 50},
  "cpus": 2, "load": [0.5, 0.25, 0.125], "swap": {"total": 10, "free": 4}}}`

	// A backfilled report keeps the time it was collected at
	postResourcesMonitoring(t, app, d, clientcollection, "time=01-10-2026_08:00:00.000000", body)
	// The live report
	before := time.Now().UTC().Add(-time.Second)
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", body)

	samples, err := app.FindRecordsByFilter("device_resources", "", "time", 0, 0)
	assert.Nil(t, err)
	assert.Equal(t, 2, len(samples))

	s := samples[0]
	assert.Equal(t, d.Id, s.GetString("device"))
	assert.Equal(t, time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC), s.GetDateTime("time").Time())
	assert.Equal(t, 0.5, s.GetFloat("load1"))
	assert.Equal(t, 0.25, s.GetFloat("load5"))
	assert.Equal(t, 0.125, s.GetFloat("load15"))
	assert.Equal(t, 2, s.GetInt("cpus"))
	assert.Equal(t, 1000, s.GetInt("mem_total"))
	assert.Equal(t, 600, s.GetInt("mem_available"))
	assert.Equal(t, 400, s.GetInt("mem_free"))
	assert.Equal(t, 100, s.GetInt("mem_cached"))
	assert.Equal(t, 50, s.GetInt("mem_buffered"))
	assert.Equal(t, 10, s.GetInt("swap_total"))
	assert.Equal(t, 4, s.GetInt("swap_free"))
	assert.Equal(t, 2359397, s.GetInt("uptime"))

	// Without a time the sample is stamped on arrival
	assert.True(t, samples[1].GetDateTime("time").Time().After(before))

	// An empty resources block stores nothing
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", `{"type": "DeviceMonitoring", "interfaces": []}`)
	samples, err = app.FindAllRecords("device_resources")
	assert.Nil(t, err)
	assert.Equal(t, 2, len(samples))

	// The uptime alone is still worth a sample
	postResourcesMonitoring(t, app, d, clientcollection, "time=01-10-2026_09:00:00.000000", `{"type": "DeviceMonitoring", "interfaces": [], "general": {"uptime": 42}}`)
	uptimeOnly, err := app.FindFirstRecordByFilter("device_resources", "time = {:time}", dbx.Params{"time": "2026-10-01 09:00:00.000Z"})
	assert.Nil(t, err)
	assert.Equal(t, 42, uptimeOnly.GetInt("uptime"))
	assert.Equal(t, 0, uptimeOnly.GetInt("mem_total"))
}

func clientInterface(name string, ssid string, frequency int, clients string) string {
	return `{"type": "wireless", "name": "` + name + `", "mac": "aa:bb:cc:dd:ee:ff",
  "wireless": {"ssid": "` + ssid + `", "frequency": ` + strconv.Itoa(frequency) + `, "htmode": "HE20", "clients": [` + clients + `]}}`
}

func clientMonitoringPayload(interfaces ...string) string {
	return `{"type": "DeviceMonitoring", "interfaces": [` + strings.Join(interfaces, ",") + `]}`
}

func TestHandleMonitoringStoresClientSamples(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientResourcesCollection(t, app, clientcollection, devicecollection)
	enableHistory(t, app, 1)

	newDevice := func(name string) *core.Record {
		d := core.NewRecord(devicecollection)
		d.Set("name", name)
		d.Set("health_status", "healthy")
		assert.Nil(t, app.Save(d))
		return d
	}
	ap1 := newDevice("ap1")
	ap2 := newDevice("ap2")

	// Two SSIDs on the same AP, on different bands, each with its own clients
	postResourcesMonitoring(t, app, ap1, clientcollection, "time=01-10-2026_08:00:00.000000", clientMonitoringPayload(
		clientInterface("phy1-ap0", "Home", 5180, `
    {"mac": "11:22:33:44:55:66", "assoc": true, "signal": -60, "bytes": {"rx": 1000, "tx": 2000}},
    {"mac": "aa:aa:aa:aa:aa:aa", "assoc": false, "signal": -90, "bytes": {"rx": 5, "tx": 6}}`),
		clientInterface("phy0-ap1", "IoT", 2412, `
    {"mac": "66:55:44:33:22:11", "assoc": true, "signal": -70, "bytes": {"rx": 30, "tx": 40}}`),
	))
	// The first client roamed to the other AP, with restarted counters
	postResourcesMonitoring(t, app, ap2, clientcollection, "time=01-10-2026_08:00:30.000000", clientMonitoringPayload(
		clientInterface("phy1-ap0", "Home", 5180, `{"mac": "11:22:33:44:55:66", "assoc": true, "signal": -55, "bytes": {"rx": 10, "tx": 20}}`)))

	samples, err := app.FindRecordsByFilter("client_resources", "", "time,rx_bytes", 0, 0)
	assert.Nil(t, err)
	assert.Equal(t, 3, len(samples))

	roamer, err := app.FindFirstRecordByData(clientcollection, "mac_address", "11:22:33:44:55:66")
	assert.Nil(t, err)
	other, err := app.FindFirstRecordByData(clientcollection, "mac_address", "66:55:44:33:22:11")
	assert.Nil(t, err)

	type sample struct {
		client, device, ssid, band string
		signal                     int
		time                       time.Time
		rx, tx                     int
	}
	got := []sample{}
	for _, s := range samples {
		got = append(got, sample{s.GetString("client"), s.GetString("device"), s.GetString("ssid"), s.GetString("band"), s.GetInt("signal"), s.GetDateTime("time").Time(), s.GetInt("rx_bytes"), s.GetInt("tx_bytes")})
	}
	at := func(sec int) time.Time { return time.Date(2026, 10, 1, 8, 0, sec, 0, time.UTC) }
	assert.Equal(t, []sample{
		{other.Id, ap1.Id, "IoT", "2.4", -70, at(0), 30, 40},
		{roamer.Id, ap1.Id, "Home", "5", -60, at(0), 1000, 2000},
		{roamer.Id, ap2.Id, "Home", "5", -55, at(30), 10, 20},
	}, got)
	// the same signal as the clients list
	assert.Equal(t, -55, roamer.GetInt("signal"))

	// A client that is not associated has no record and no history
	_, err = app.FindFirstRecordByData(clientcollection, "mac_address", "aa:aa:aa:aa:aa:aa")
	assert.NotNil(t, err)

	// Deleting the client deletes its history
	assert.Nil(t, app.Delete(other))
	samples, err = app.FindAllRecords("client_resources")
	assert.Nil(t, err)
	assert.Equal(t, 2, len(samples))
}

func TestHandleMonitoringSkipsClientThatFailsToSave(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	// As in production: a frequency outside the known bands fails validation.
	clientcollection.Fields.Add(&core.SelectField{Name: "band", MaxSelect: 1, Values: []string{"2.4", "5", "6", "60"}})
	assert.Nil(t, app.Save(clientcollection))
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupDeviceResourcesCollection(t, app, devicecollection)
	enableHistory(t, app, 1)

	d := core.NewRecord(devicecollection)
	d.Set("name", "ap1")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	interfaces := strings.Join([]string{
		clientInterface("phy0-ap0", "Home", 5180, `{"mac": "11:11:11:11:11:11", "assoc": true, "signal": -60}`),
		clientInterface("phy1-ap0", "Home", 9999, `{"mac": "22:22:22:22:22:22", "assoc": true, "signal": -60}`),
		clientInterface("phy2-ap0", "Home", 2412, `{"mac": "33:33:33:33:33:33", "assoc": true, "signal": -60}`),
	}, ",")
	body := `{"type": "DeviceMonitoring", "interfaces": [` + interfaces + `], "general": {"uptime": 42}}`

	// Succeeds, so the agent doesn't keep resending a report that can't be stored
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", body)

	_, err := app.FindFirstRecordByData(clientcollection, "mac_address", "22:22:22:22:22:22")
	assert.NotNil(t, err)

	// The clients around it are stored
	for _, mac := range []string{"11:11:11:11:11:11", "33:33:33:33:33:33"} {
		_, err := app.FindFirstRecordByData(clientcollection, "mac_address", mac)
		assert.Nil(t, err, mac)
	}

	// and so is what the report holds after the clients
	samples, err := app.FindAllRecords("device_resources")
	assert.Nil(t, err)
	assert.Equal(t, 1, len(samples))
}

func TestHandleMonitoringIgnoresStaleClients(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientResourcesCollection(t, app, clientcollection, devicecollection)
	enableHistory(t, app, 1)

	newDevice := func(name string) *core.Record {
		d := core.NewRecord(devicecollection)
		d.Set("name", name)
		d.Set("health_status", "healthy")
		assert.Nil(t, app.Save(d))
		return d
	}
	ap1 := newDevice("ap1")
	ap2 := newDevice("ap2")

	report := func(ap *core.Record, sec int, rx int) {
		clients := ""
		if rx >= 0 {
			clients = `{"mac": "11:22:33:44:55:66", "assoc": true, "signal": -60, "bytes": {"rx": ` + strconv.Itoa(rx) + `, "tx": ` + strconv.Itoa(rx) + `}}`
		}
		postResourcesMonitoring(t, app, ap, clientcollection, fmt.Sprintf("time=01-10-2026_08:%02d:%02d.000000", sec/60, sec%60),
			clientMonitoringPayload(clientInterface("phy1-ap0", "Home", 5180, clients)))
	}
	const absent = -1
	report(ap1, 0, 1000)
	report(ap1, 15, 1100)
	// roamed to ap2, ap1 keeps listing it with frozen counters
	report(ap2, 20, 10)
	report(ap1, 30, 1100)
	report(ap2, 35, 50)
	report(ap1, 45, 1100)
	// roamed back to ap1 with restarted counters, ap2 keeps listing it
	report(ap1, 60, 5)
	report(ap2, 65, 50)
	report(ap1, 75, 30)
	// ap1 expired its entry while ap2 still lists it: ap2 takes over
	report(ap1, 90, absent)
	report(ap2, 95, 50)

	samples, err := app.FindRecordsByFilter("client_resources", "", "time", 0, 0)
	assert.Nil(t, err)
	type sample struct {
		device string
		sec    int
	}
	got := []sample{}
	for _, s := range samples {
		got = append(got, sample{s.GetString("device"), int(s.GetDateTime("time").Time().Sub(time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)).Seconds())})
	}
	assert.Equal(t, []sample{
		{ap1.Id, 0}, {ap1.Id, 15},
		{ap2.Id, 20}, {ap2.Id, 35},
		{ap1.Id, 60}, {ap1.Id, 75},
		{ap2.Id, 95},
	}, got)

	client, err := app.FindFirstRecordByData(clientcollection, "mac_address", "11:22:33:44:55:66")
	assert.Nil(t, err)
	assert.Equal(t, ap2.Id, client.GetString("device"))
}

func TestHandleMonitoringStoresNoClientSamplesWithZeroRetention(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientResourcesCollection(t, app, clientcollection, devicecollection)
	settingscollection := setupSettingsCollection(t, app)

	setting := core.NewRecord(settingscollection)
	setting.Set("name", "history_retention_days")
	setting.Set("value", "0")
	assert.Nil(t, app.Save(setting))

	d := core.NewRecord(devicecollection)
	d.Set("name", "ap1")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	postResourcesMonitoring(t, app, d, clientcollection, "current=true", clientMonitoringPayload(
		clientInterface("phy1-ap0", "Home", 5180, `{"mac": "11:22:33:44:55:66", "assoc": true, "signal": -60, "bytes": {"rx": 1000, "tx": 2000}}`)))

	// The client itself is still updated, only its history is not kept
	_, err := app.FindFirstRecordByData(clientcollection, "mac_address", "11:22:33:44:55:66")
	assert.Nil(t, err)
	samples, err := app.FindAllRecords("client_resources")
	assert.Nil(t, err)
	assert.Equal(t, 0, len(samples))
}

func TestHandleMonitoringStoresNoResourcesWithZeroRetention(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupDeviceResourcesCollection(t, app, devicecollection)
	settingscollection := setupSettingsCollection(t, app)

	setting := core.NewRecord(settingscollection)
	setting.Set("name", "history_retention_days")
	setting.Set("value", "0")
	assert.Nil(t, app.Save(setting))

	d := core.NewRecord(devicecollection)
	d.Set("name", "ap1")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	body := `{"type": "DeviceMonitoring", "interfaces": [], "resources": {
  "memory": {"total": 1000, "available": 600}, "cpus": 2, "load": [0.5, 0.25, 0.125]}}`
	postResourcesMonitoring(t, app, d, clientcollection, "current=true", body)
	postResourcesMonitoring(t, app, d, clientcollection, "time=01-10-2026_08:00:00.000000", body)

	samples, err := app.FindAllRecords("device_resources")
	assert.Nil(t, err)
	assert.Equal(t, 0, len(samples))
}

// Verify an empty monitoring request is correctly ignored
func TestUpdateMonitoringEmptyBody(t *testing.T) {
	var err error
	app, _ := tests.NewTestApp()
	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/", strings.NewReader(""))
	assert.Equal(t, err, nil)
	event.Request.SetPathValue("key", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	event.Request.Header.Set("content-type", "application/json")
	// Write this in lower case to verify the case insensitivity
	event.Request.Header.Set("content-length", "0")
	event.App = app
	rec := httptest.NewRecorder()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	// Add a device
	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	err = app.Save(d)
	assert.Equal(t, nil, err)

	event.Response = rec

	// Verify the valid, but empty response
	response, report := handleMonitoring(&event, app, d, clientcollection)
	radios := report.radios
	assert.Equal(t, response, nil)
	// No radio information was carried by this request; updateRadios must not
	// treat that as "every radio is down".
	assert.Nil(t, radios)
	httpResponse := rec.Result()
	defer httpResponse.Body.Close()
	body, err := io.ReadAll(httpResponse.Body)
	assert.Equal(t, nil, err)
	assert.Equal(t, 200, httpResponse.StatusCode)
	assert.Equal(t, "", string(body))
}

// Verify the OpenSoho radio dump (scripts/dump-radios.uc) is accepted and
// parsed by the monitoring endpoint.
func TestUpdateMonitoringOpenSoho(t *testing.T) {
	json := `
{
  "type": "OpenSoho",
  "radios": [
    {
      "name": "radio0",
      "phy": "phy0",
      "disabled": "0",
      "info": {
        "channel": 36,
        "frequency": 5180,
        "txpower": 23,
        "country": "BE",
        "hwmodes": ["a", "n", "ac"],
        "htmodes": ["HT20", "HT40", "VHT20", "VHT40", "VHT80"]
      },
      "freqlist": {
        "results": [
          {"channel": 36, "mhz": 5180, "restricted": false},
          {"channel": 40, "mhz": 5200, "restricted": false}
        ]
      },
      "txpowerlist": {
        "results": [
          {"dbm": 0, "mw": 1},
          {"dbm": 23, "mw": 199}
        ]
      }
    },
    {
      "name": "radio1",
      "phy": "phy1",
      "disabled": "1",
      "info": {
        "channel": 11,
        "frequency": 2462,
        "txpower": 20,
        "country": "BE",
        "hwmodes": ["b", "g", "n"],
        "htmodes": ["HT20", "HT40"]
      },
      "freqlist": {
        "results": [
          {"channel": 1, "mhz": 2412, "restricted": false}
        ]
      },
      "txpowerlist": {
        "results": [
          {"dbm": 0, "mw": 1},
          {"dbm": 20, "mw": 100}
        ]
      }
    }
  ]
}`
	var err error
	app, _ := tests.NewTestApp()
	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/", strings.NewReader(json))
	assert.Equal(t, err, nil)
	event.Request.SetPathValue("key", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	event.Request.Header.Set("content-type", "application/json")
	event.App = app
	rec := httptest.NewRecorder()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupRadioCollection(t, app, devicecollection)

	// Add a device
	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	err = app.Save(d)
	assert.Equal(t, nil, err)

	event.Response = rec

	// The endpoint accepts the payload with an empty 200 response.
	response, report := handleMonitoring(&event, app, d, clientcollection)
	radios := report.radios
	assert.Equal(t, nil, response)
	httpResponse := rec.Result()
	defer httpResponse.Body.Close()
	body, err := io.ReadAll(httpResponse.Body)
	assert.Equal(t, nil, err)
	assert.Equal(t, 200, httpResponse.StatusCode)
	assert.Equal(t, "", string(body))

	// The dump enumerates the UCI wifi-devices, so both radios are discovered
	// even though radio1 is switched off in UCI.
	assert.Equal(t, 2, len(radios))
	assert.Equal(t, false, radios[0].Disabled)
	assert.Equal(t, true, radios[1].Disabled)

	updateRadios(d, app, radios, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, 5180, r.GetInt("frequency"))
		assert.Equal(t, true, r.GetBool("enabled"))
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "1")
		assert.Equal(t, nil, err)
		assert.Equal(t, 2462, r.GetInt("frequency"))
		assert.Equal(t, false, r.GetBool("enabled"))
	}
}

// A PoE dump shares the OpenSoho type but carries no radios, so it must leave
// the radios collection alone.
func TestUpdateMonitoringOpenSohoPoeOnly(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/",
		strings.NewReader(`{"type":"OpenSoho","poe":{"budget":65,"consumption":4.1,`+
			`"ports":{"lan1":{"priority":2,"mode":"auto","status":"delivering","consumption":4.1}}}}`))
	assert.Nil(t, err)
	event.Request.Header.Set("content-type", "application/json")
	event.App = app
	event.Response = httptest.NewRecorder()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	// The enabled flag is only tracked while the device's config is applied,
	// so without this the disable branch is skipped and this test passes
	// without ever reaching the code it guards.
	d.Set("config_status", records.ConfigStatusApplied)
	assert.Nil(t, app.Save(d))

	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 23}}, true, true)

	response, report := handleMonitoring(&event, app, d, clientcollection)
	radios := report.radios
	assert.Nil(t, response)
	assert.Equal(t, 0, len(radios))

	updateRadios(d, app, radios, true, true)
	radiocount, err := app.CountRecords("radios")
	assert.Nil(t, err)
	assert.Equal(t, int64(1), radiocount)

	r, err := app.FindFirstRecordByData("radios", "radio", "0")
	assert.Nil(t, err)
	assert.Equal(t, true, r.GetBool("enabled"))
}

// The radios dump and the PoE dump land in the same openwisp-monitoring spool
// and are uploaded in the same cycle, so the server sees them interleaved.
// Replaying that sequence must leave the enabled flag steady: only the radios
// dump knows which wifi-devices exist, the PoE dump says nothing about them.
func TestUpdateMonitoringOpenSohoPoeInterleavedWithRadios(t *testing.T) {
	const radiosDump = `{"type":"OpenSoho","radios":[
		{"name":"radio0","disabled":"0","info":{"channel":1,"frequency":2412,"txpower":20}},
		{"name":"radio1","disabled":"0","info":{"channel":36,"frequency":5180,"txpower":23}}
	]}`
	const poeDump = `{"type":"OpenSoho","poe":{"budget":65,"consumption":4.1,` +
		`"ports":{"lan1":{"priority":2,"mode":"auto","status":"delivering","consumption":4.1}}}}`

	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	d.Set("config_status", records.ConfigStatusApplied)
	assert.Nil(t, app.Save(d))

	// Mirrors the monitoring endpoint: parse the payload, then feed the radios
	// it yielded to updateRadios.
	post := func(body string) {
		t.Helper()
		event := core.RequestEvent{}
		event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/", strings.NewReader(body))
		assert.Nil(t, err)
		event.Request.Header.Set("content-type", "application/json")
		event.App = app
		event.Response = httptest.NewRecorder()

		response, report := handleMonitoring(&event, app, d, clientcollection)
		radios := report.radios
		assert.Nil(t, response)
		updateRadios(d, app, radios, true, true)
	}

	assertBothEnabled := func(step string) {
		t.Helper()
		radiocount, err := app.CountRecords("radios")
		assert.Nil(t, err)
		assert.Equal(t, int64(2), radiocount, step)
		for _, num := range []string{"0", "1"} {
			r, err := app.FindFirstRecordByData("radios", "radio", num)
			assert.Nil(t, err)
			assert.Equal(t, true, r.GetBool("enabled"), step+": radio"+num)
		}
	}

	post(radiosDump)
	assertBothEnabled("after the first radios dump")

	post(poeDump)
	assertBothEnabled("after a PoE dump carrying no radios")

	post(radiosDump)
	assertBothEnabled("after the next radios dump")
}

func TestUciBool(t *testing.T) {
	cases := map[string]bool{
		"1": true, "on": true, "true": true, "yes": true, "enabled": true,
		"ON": true, " 1 ": true,
		"0": false, "": false, "off": false, "no": false, "false": false,
		"2": false, "disabled": false,
	}
	for value, expected := range cases {
		assert.Equal(t, expected, uciBool(value), "uciBool(%q)", value)
	}
}

// The dump names radios by their UCI section, which is the index the radios
// collection is keyed on.
func TestRadiosFromOpenSoho(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	d := core.NewRecord(core.NewBaseCollection("devices"))

	var onair, idle, bogus OpenSohoRadio
	onair.Name = "radio0"
	onair.Disabled = "0"
	onair.Info = IwinfoInfo{Channel: 36, Frequency: 5180, TxPower: 23}
	idle.Name = "radio1"
	idle.Disabled = "1"
	bogus.Name = "wifi-iface"

	radios := radiosFromOpenSoho(app, d, OpenSohoData{
		Type:   "OpenSoho",
		Radios: []OpenSohoRadio{onair, idle, bogus},
	})

	assert.Equal(t, 2, len(radios), "the unparseable name should be skipped")
	assert.Equal(t, Radio{Frequency: 5180, Channel: 36, TxPower: 23}, radios[0])
	// An idle radio reports no operating values, only that it exists.
	assert.Equal(t, Radio{Disabled: true}, radios[1])
}

// Currently should be a nop, but will be implemented later
func TestUpdateRadiosOnOpenSOHOData(t *testing.T) {
	json := `
{
  "type": "OpenSoho",
  "radios": [
    {
      "name": "radio0",
      "phy": "phy0",
      "disabled": "0",
      "info": {
        "channel": 36,
        "frequency": 5180,
        "txpower": 23,
        "country": "BE",
        "hwmodes": ["a", "n", "ac"],
        "htmodes": ["HT20", "HT40", "VHT20", "VHT40", "VHT80"]
      },
      "freqlist": {"results": [{"channel": 36, "mhz": 5180, "restricted": false}]},
      "txpowerlist": {"results": [{"dbm": 23, "mw": 199}]}
    },
    {
      "name": "radio1",
      "phy": "phy1",
      "disabled": "1",
      "info": {
        "channel": 11,
        "frequency": 2462,
        "txpower": 20,
        "country": "BE",
        "hwmodes": ["b", "g", "n"],
        "htmodes": ["HT20", "HT40"]
      },
      "freqlist": {"results": [{"channel": 1, "mhz": 2412, "restricted": false}]},
      "txpowerlist": {"results": [{"dbm": 20, "mw": 100}]}
    }
  ]
}`
	var err error
	app, _ := tests.NewTestApp()
	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("POST", "/api/v1/monitoring/device/", strings.NewReader(json))
	assert.Equal(t, err, nil)
	event.Request.SetPathValue("key", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	event.Request.Header.Set("content-type", "application/json")
	event.App = app
	rec := httptest.NewRecorder()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	assert.Equal(t, nil, app.Save(d))

	for _, radionum := range []int{0, 1} {
		r := core.NewRecord(radiocollection)
		r.Set("device", d.Id)
		r.Set("radio", radionum)
		r.Set("enabled", true)
		r.Set("tx_power_mode", "auto")
		assert.Equal(t, nil, app.Save(r))
	}

	event.Response = rec

	// Exactly the call-site pair from opensoho.go's monitoring endpoint.
	_, report := handleMonitoring(&event, app, d, clientcollection)
	radios := report.radios
	updateRadios(d, app, radios, true, true)

	for _, radionum := range []int{0, 1} {
		r, err := app.FindFirstRecordByData("radios", "radio", radionum)
		assert.Equal(t, nil, err)
		assert.Equal(t, true, r.GetBool("enabled"), "radio %d must stay enabled after an OpenSoho dump", radionum)
	}
}

// Verify the OpenSoho payload decodes into the expected struct shape.
func TestParseOpenSohoData(t *testing.T) {
	payload := `{"type":"OpenSoho","radios":[` +
		`{"name":"radio0","phy":"phy0","band":"5g","radio_index":"0","disabled":"0",` +
		`"info":{"channel":36,"frequency":5180,"txpower":23,"country":"BE",` +
		`"hwmodes":["a","n","ac"],"htmodes":["HT20","VHT80"]},` +
		`"caps":{"ht_capa":6255,"vht_capa":865827190},` +
		`"freqlist":{"results":[{"channel":36,"mhz":5180,"restricted":false},` +
		`{"channel":52,"mhz":5260,"restricted":true}]},` +
		`"txpowerlist":{"results":[{"dbm":0,"mw":1},{"dbm":23,"mw":199}]}}]}`

	var data OpenSohoData
	err := json.Unmarshal([]byte(payload), &data)
	assert.Equal(t, nil, err)
	assert.Equal(t, "OpenSoho", data.Type)
	assert.Equal(t, 1, len(data.Radios))

	r := data.Radios[0]
	assert.Equal(t, "radio0", r.Name)
	assert.Equal(t, "phy0", r.Phy)
	assert.Equal(t, "5g", r.Band)
	assert.Equal(t, "0", r.RadioIndex)
	assert.Equal(t, "0", r.Disabled)
	assert.Equal(t, 36, r.Info.Channel)
	assert.Equal(t, 5180, r.Info.Frequency)
	assert.Equal(t, 23, r.Info.TxPower)
	// The payload above carries the pre-band-keyed "caps" shape, which still
	// decodes - under the legacy key, read against the section's own band.
	if assert.Equal(t, 1, len(r.Caps)) {
		assert.Equal(t, htmodes.Capabilities{HTCapa: 6255, VHTCapa: 865827190}, *r.Caps[""])
	}
	assert.ElementsMatch(t,
		[]string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160"}, radioHtModes(r))
	assert.Equal(t, 2, len(r.FreqList.Results))
	assert.Equal(t, 52, r.FreqList.Results[1].Channel)
	assert.Equal(t, true, r.FreqList.Results[1].Restricted)
	assert.Equal(t, 2, len(r.TxPowerList.Results))
	assert.Equal(t, 23, r.TxPowerList.Results[1].Dbm)
	assert.Equal(t, 199, r.TxPowerList.Results[1].Mw)
}

// A payload missing "caps"/"band" (e.g. a mid-rollout device still running
// the previous agent) must decode cleanly with Caps left nil, not error. The
// wiphy-wide "htmodes" iwinfo reports alongside is ignored, so such a radio
// reports no modes rather than another radio's.
func TestParseOpenSohoDataNoCaps(t *testing.T) {
	payload := `{"type":"OpenSoho","radios":[` +
		`{"name":"radio0","phy":"phy0","disabled":"0",` +
		`"info":{"channel":36,"frequency":5180,"txpower":23,"country":"BE",` +
		`"htmodes":["HT20","VHT80"]}}]}`

	var data OpenSohoData
	assert.Nil(t, json.Unmarshal([]byte(payload), &data))
	r := data.Radios[0]
	assert.Equal(t, "", r.Band)
	assert.Nil(t, r.Caps)
	assert.Nil(t, radioHtModes(r))
}

func TestParseOpenSohoDataIgnoresUnknownFlags(t *testing.T) {
	payload := `{"type":"OpenSoho",` +
		`"radios":[{"name":"radio0","phy":"phy0","disabled":"0","mode":"AP",` +
		`"info":{"channel":36,"frequency":5180,"txpower":23,"country":"BE"},` +
		`"freqlist":{"results":[{"channel":36,"mhz":5180,"restricted":false,"active":true,` +
		`"flags":["no_ir","monitor","no_160mhz","unknown"]}]},` +
		`"txpowerlist":{"results":[{"dbm":23,"mw":199,"offset":0}]}}]}`

	var data OpenSohoData
	err := json.Unmarshal([]byte(payload), &data)
	assert.Nil(t, err)
	assert.Equal(t, "OpenSoho", data.Type)
	assert.Equal(t, 1, len(data.Radios))

	// Persisting the dump must keep the schema-known flags and drop the rest,
	// rather than failing the save on an unrecognized flag.
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	handleOpenSohoMonitoring(app, d, data, false)

	rec, err := app.FindFirstRecordByFilter("radio_frequencies", "frequency = 5180")
	assert.Nil(t, err)
	assert.ElementsMatch(t, []string{"no_ir", "no_160mhz"}, rec.GetStringSlice("flags"))
}

func TestRadioBands(t *testing.T) {
	// Mixed 2.4 GHz and 5 GHz frequencies collapse to the distinct, sorted bands.
	var mixed OpenSohoRadio
	mixed.FreqList.Results = []IwinfoFreq{
		{Channel: 1, MHz: 2412},
		{Channel: 36, MHz: 5180},
		{Channel: 6, MHz: 2437},
		{Channel: 52, MHz: 5260},
	}
	assert.Equal(t, []string{"2.4", "5"}, radioBands(mixed))

	// Frequencies outside the known bands are excluded as "unknown".
	var noisy OpenSohoRadio
	noisy.FreqList.Results = []IwinfoFreq{
		{Channel: 0, MHz: 0},
		{Channel: 36, MHz: 5180},
		{Channel: 0, MHz: 1234},
	}
	assert.Equal(t, []string{"5"}, radioBands(noisy))

	// An empty frequency list yields an empty (non-nil) slice.
	assert.Equal(t, []string{}, radioBands(OpenSohoRadio{}))
}

func TestRadioHtModes(t *testing.T) {
	ac := &htmodes.Capabilities{HTCapa: 6255, VHTCapa: 865827190}
	bgn := &htmodes.Capabilities{HTCapa: 6255}

	// The section names its band, so only that band's caps are read.
	radio := OpenSohoRadio{Band: "5g", Caps: RadioCaps{"2g": bgn, "5g": ac}}
	assert.ElementsMatch(t, []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160"}, radioHtModes(radio))

	// No band named: a switchable radio really can use every band its phy
	// carries, so the modes are the union across them. VHT is 5 GHz-gated and
	// so contributed by that entry alone.
	radio = OpenSohoRadio{Caps: RadioCaps{"2g": bgn, "5g": ac}}
	assert.ElementsMatch(t, []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160"}, radioHtModes(radio))

	// No caps at all: no modes, rather than iwinfo's whole-wiphy union.
	assert.Nil(t, radioHtModes(OpenSohoRadio{Band: "5g"}))

	// Caps that decode to nothing report nothing.
	assert.Nil(t, radioHtModes(OpenSohoRadio{Band: "5g", Caps: RadioCaps{"5g": {}}}))

	// A dump predating the band-keyed shape: the single blob is read against
	// the band the section declares.
	radio = OpenSohoRadio{Band: "5g", Caps: RadioCaps{"": ac}}
	assert.ElementsMatch(t, []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160"}, radioHtModes(radio))

	// ... and with no band to read it against, it says nothing.
	assert.Nil(t, radioHtModes(OpenSohoRadio{Caps: RadioCaps{"": ac}}))

	// A band the phy doesn't carry falls through to the union rather than
	// reporting nothing.
	radio = OpenSohoRadio{Band: "6g", Caps: RadioCaps{"2g": bgn}}
	assert.ElementsMatch(t, []string{"HT20", "HT40"}, radioHtModes(radio))
}

// TestRadioCapsUnmarshalJSON pins the two wire shapes apart: a device still
// running the previous script sends one unkeyed blob and must keep parsing.
func TestRadioCapsUnmarshalJSON(t *testing.T) {
	var keyed RadioCaps
	assert.Nil(t, json.Unmarshal([]byte(`{"5g":{"ht_capa":6255},"6g":{"eht_cap_phy":[234,109]}}`), &keyed))
	assert.Equal(t, 2, len(keyed))
	assert.Equal(t, uint16(6255), keyed["5g"].HTCapa)
	assert.Equal(t, htmodes.CapPHY{234, 109}, keyed["6g"].EHTCapPHY)

	var legacy RadioCaps
	assert.Nil(t, json.Unmarshal([]byte(`{"ht_capa":6255,"he_cap_phy":[12,32]}`), &legacy))
	if assert.Equal(t, 1, len(legacy)) {
		assert.Equal(t, uint16(6255), legacy[""].HTCapa)
		assert.Equal(t, htmodes.CapPHY{12, 32}, legacy[""].HECapPHY)
	}

	var absent RadioCaps
	assert.Nil(t, json.Unmarshal([]byte(`null`), &absent))
	assert.Nil(t, absent)
}

const realOpenSohoPayload = `{"type":"OpenSoho","poe":{
	"firmware": "v16.17",
	"mcu": "Nuvoton M05xx LAN Microcontroller",
	"budget": 55.000000,
	"consumption": 61.599998,
	"ports": {
		"lan1": {
			"priority": 0,
			"mode": "PoE",
			"status": "Searching"
		},
		"lan2": {
			"priority": 0,
			"mode": "PoE",
			"status": "Delivering power",
			"consumption": 3.300000
		},
		"lan3": {
			"priority": 0,
			"mode": "PoE",
			"status": "Delivering power",
			"consumption": 4.400000
		}
	}
},"lldp":{
  "lldp": {
    "interface": [
      {
        "lan1": {
          "via": "LLDP",
          "rid": "2",
          "age": "1 day, 23:43:33",
          "chassis": {
            "OpenWrt-Garage": {
              "id": {
                "type": "mac",
                "value": "30:23:03:df:00:00"
              },
              "descr": "OpenWrt 24.10.4 @ OpenWrt-Garage",
              "mgmt-ip": [
                "192.168.0.1",
                "fdb6:c182:55c6::1"
              ],
              "mgmt-iface": [
                "10",
                "10"
              ],
              "capability": [
                {
                  "type": "Bridge",
                  "enabled": true
                },
                {
                  "type": "Router",
                  "enabled": true
                },
                {
                  "type": "Wlan",
                  "enabled": false
                },
                {
                  "type": "Station",
                  "enabled": false
                }
              ]
            }
          },
          "port": {
            "id": {
              "type": "mac",
              "value": "30:23:03:df:00:00"
            },
            "descr": "lan1",
            "ttl": "120"
          }
        }
      },
      {
        "lan3": {
          "via": "LLDP",
          "rid": "1",
          "age": "1 day, 23:44:26",
          "chassis": {
            "EAP615-03-One": {
              "id": {
                "type": "mac",
                "value": "3c:78:95:18:00:00"
              },
              "descr": "OpenWrt 25.12.0 @ EAP615-03-One",
              "mgmt-ip": [
                "192.168.0.244",
                "fd07:7b79:9bc6::1"
              ],
              "mgmt-iface": [
                "8",
                "8"
              ],
              "capability": [
                {
                  "type": "Bridge",
                  "enabled": true
                },
                {
                  "type": "Router",
                  "enabled": true
                },
                {
                  "type": "Wlan",
                  "enabled": false
                },
                {
                  "type": "Station",
                  "enabled": false
                }
              ]
            }
          },
          "port": {
            "id": {
              "type": "mac",
              "value": "3c:78:95:18:00:00"
            },
            "descr": "lan0",
            "ttl": "120"
          }
        }
      }
    ]
  }
}}`

func TestHandleOpenSohoMonitoringRealPayload(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)
	setupPoeCollection(t, app, devicecollection)
	setupLldpCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	var data OpenSohoData
	assert.Nil(t, json.Unmarshal([]byte(realOpenSohoPayload), &data))

	// Parse: PoE (extra firmware/mcu fields ignored) and LLDP neighbours.
	assert.Equal(t, "OpenSoho", data.Type)
	if assert.NotNil(t, data.Poe) {
		assert.Equal(t, 55.0, data.Poe.Budget)
		assert.Equal(t, 61.599998, data.Poe.Consumption)
		assert.Equal(t, 3, len(data.Poe.Ports))
	}
	if assert.NotNil(t, data.Lldp) {
		assert.Equal(t, []lldp.Neighbor{
			{Port: "lan1", Name: "OpenWrt-Garage", Mac: "30:23:03:df:00:00"},
			{Port: "lan3", Name: "EAP615-03-One", Mac: "3c:78:95:18:00:00"},
		}, data.Lldp.Normalized())
	}

	handleOpenSohoMonitoring(app, d, data, false)

	lldpRecs, err := app.FindAllRecords("lldp", dbx.HashExp{"device": d.Id})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(lldpRecs))

	lan1, err := app.FindFirstRecordByFilter("lldp", "port = 'lan1'")
	assert.Nil(t, err)
	assert.Equal(t, d.Id, lan1.GetString("device"))
	assert.Equal(t, "OpenWrt-Garage", lan1.GetString("neighbor_name"))
	assert.Equal(t, "30:23:03:df:00:00", lan1.GetString("neighbor_mac_address"))

	lan3, err := app.FindFirstRecordByFilter("lldp", "port = 'lan3'")
	assert.Nil(t, err)
	assert.Equal(t, "EAP615-03-One", lan3.GetString("neighbor_name"))
	assert.Equal(t, "3c:78:95:18:00:00", lan3.GetString("neighbor_mac_address"))

	poeRecs, err := app.FindAllRecords("poe", dbx.HashExp{"device": d.Id})
	assert.Nil(t, err)
	assert.Equal(t, 3, len(poeRecs))

	poeLan2, err := app.FindFirstRecordByFilter("poe", "port = 'lan2'")
	assert.Nil(t, err)
	assert.Equal(t, "Delivering power", poeLan2.GetString("status"))
	assert.Equal(t, 3.3, poeLan2.GetFloat("consumption"))
}

func TestHandleOpenSohoMonitoring(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	var radio0 OpenSohoRadio
	radio0.Name = "radio0"
	radio0.FreqList.Results = []IwinfoFreq{
		{Channel: 1, MHz: 2412},
		{Channel: 36, MHz: 5180, Flags: []string{"no_ir", "no_160mhz"}},
	}
	radio0.TxPowerList = &IwinfoTxPowerList{Results: []IwinfoTxPower{
		{Dbm: 0, Mw: 1},
		{Dbm: 23, Mw: 199},
	}}
	radio0.Caps = RadioCaps{"5g": {HTCapa: 6255, VHTCapa: 1}}
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio0}}, false)

	recs, err := app.FindAllRecords("radio_frequencies", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(recs))

	// The 5180 MHz entry keeps its channel, device, radio index and flags.
	r5180, err := app.FindFirstRecordByFilter("radio_frequencies", "frequency = 5180")
	assert.Nil(t, err)
	assert.Equal(t, 36, r5180.GetInt("channel"))
	assert.Equal(t, d.Id, r5180.GetString("device"))
	assert.Equal(t, 0, r5180.GetInt("radio"))
	assert.ElementsMatch(t, []string{"no_ir", "no_160mhz"}, r5180.GetStringSlice("flags"))
	id5180 := r5180.Id

	// The advertised tx powers are persisted with their device, radio index and mw.
	txrecs, err := app.FindAllRecords("radio_tx_powers", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(txrecs))

	tp23, err := app.FindFirstRecordByFilter("radio_tx_powers", "dbm = 23")
	assert.Nil(t, err)
	assert.Equal(t, 199, tp23.GetInt("mw"))
	assert.Equal(t, d.Id, tp23.GetString("device"))
	assert.Equal(t, 0, tp23.GetInt("radio"))
	id23 := tp23.Id

	// The decoded htmodes land in a single row for this (device, radio).
	htrecs, err := app.FindAllRecords("radio_ht_modes", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 1, len(htrecs))
	assert.ElementsMatch(t,
		[]string{"HT20", "HT40", "VHT20", "VHT40", "VHT80"},
		htrecs[0].GetStringSlice("ht_modes"))
	idht := htrecs[0].Id

	// Re-running with a still-present 5180 MHz adjusts its row in place rather
	// than deleting and re-creating it: the record ID is preserved while the
	// changed channel/flags are applied. The dropped 2412 MHz row is deleted and
	// the new 5200 MHz row is inserted.
	radio0.FreqList.Results = []IwinfoFreq{
		{Channel: 40, MHz: 5180, Flags: []string{"no_ir"}},
		{Channel: 44, MHz: 5200},
	}
	// Tx powers reconcile the same way: dbm 23 stays (row reused, mw refreshed),
	// dbm 0 is dropped and dbm 20 is added.
	radio0.TxPowerList = &IwinfoTxPowerList{Results: []IwinfoTxPower{
		{Dbm: 23, Mw: 200},
		{Dbm: 20, Mw: 100},
	}}
	// A firmware upgrade adds HE support: the single row is updated in place.
	radio0.Caps = RadioCaps{"5g": {HTCapa: 6255, VHTCapa: 1, HECapPHY: []byte{0x02}}}
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio0}}, false)

	recs, err = app.FindAllRecords("radio_frequencies", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(recs))

	r5180, err = app.FindFirstRecordByFilter("radio_frequencies", "frequency = 5180")
	assert.Nil(t, err)
	assert.Equal(t, id5180, r5180.Id, "5180 MHz row must be updated in place, not re-created")
	assert.Equal(t, 40, r5180.GetInt("channel"))
	assert.ElementsMatch(t, []string{"no_ir"}, r5180.GetStringSlice("flags"))

	_, err = app.FindFirstRecordByFilter("radio_frequencies", "frequency = 2412")
	assert.NotNil(t, err, "dropped 2412 MHz row should be deleted")

	r5200, err := app.FindFirstRecordByFilter("radio_frequencies", "frequency = 5200")
	assert.Nil(t, err)
	assert.Equal(t, 44, r5200.GetInt("channel"))

	txrecs, err = app.FindAllRecords("radio_tx_powers", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(txrecs))

	tp23, err = app.FindFirstRecordByFilter("radio_tx_powers", "dbm = 23")
	assert.Nil(t, err)
	assert.Equal(t, id23, tp23.Id, "dbm 23 row must be updated in place, not re-created")
	assert.Equal(t, 200, tp23.GetInt("mw"))

	_, err = app.FindFirstRecordByFilter("radio_tx_powers", "dbm = 0")
	assert.NotNil(t, err, "dropped dbm 0 row should be deleted")

	tp20, err := app.FindFirstRecordByFilter("radio_tx_powers", "dbm = 20")
	assert.Nil(t, err)
	assert.Equal(t, 100, tp20.GetInt("mw"))

	htrecs, err = app.FindAllRecords("radio_ht_modes", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 1, len(htrecs))
	assert.Equal(t, idht, htrecs[0].Id, "ht modes row must be updated in place, not re-created")
	assert.ElementsMatch(t,
		[]string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "HE20", "HE40"},
		htrecs[0].GetStringSlice("ht_modes"))

	// A dump with no usable htmodes drops the row, so validation falls back to
	// the per-band list rather than rejecting everything.
	radio0.Caps = nil
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio0}}, false)

	htrecs, err = app.FindAllRecords("radio_ht_modes", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Empty(t, htrecs)
}

// U-NII-4 (channels 169/173/177) sits above frequencyToChannel's old 5825 MHz
// ceiling; a real dump advertising it (bug/radio_dump.json) must still sync
// into radio_frequencies with the right channel and a resolvable band.
func TestHandleOpenSohoMonitoringUnii4Frequencies(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	var radio1 OpenSohoRadio
	radio1.Name = "radio1"
	radio1.FreqList.Results = []IwinfoFreq{
		{Channel: 36, MHz: 5180},
		{Channel: 165, MHz: 5825, Flags: []string{"no_160mhz"}},
		{Channel: 169, MHz: 5845, Flags: []string{"no_ht40-", "no_160mhz"}},
		{Channel: 173, MHz: 5865, Flags: []string{"no_160mhz"}},
	}
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio1}}, false)

	recs, err := app.FindAllRecords("radio_frequencies", dbx.HashExp{"device": d.Id, "radio": 1})
	assert.Nil(t, err)
	assert.Equal(t, 4, len(recs))

	for _, tt := range []struct {
		freq, channel int
	}{
		{5845, 169},
		{5865, 173},
	} {
		rec, err := app.FindFirstRecordByFilter("radio_frequencies",
			"device = {:device} && radio = 1 && frequency = {:freq}",
			dbx.Params{"device": d.Id, "freq": tt.freq})
		assert.Nil(t, err, tt.freq)
		assert.Equal(t, tt.channel, rec.GetInt("channel"), tt.freq)
		// The stored frequency must still resolve to the 5 GHz band, not
		// "unknown" - that's the divergence this test guards against.
		assert.Equal(t, "5", frequencyToBand(rec.GetInt("frequency")), tt.freq)
	}
}

// On single-wiphy multi-radio hardware (issue #59), iwinfo answers for the
// whole wiphy, so all three radios would report one union. The band-keyed
// "caps" decode a different, correctly band-scoped list per radio.
func TestHandleOpenSohoMonitoringSharedWiphyCaps(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	radio0 := OpenSohoRadio{Name: "radio0", Phy: "phy0", Band: "2g"}
	radio0.Caps = RadioCaps{"2g": {
		HTCapa:    0x9ff,
		HECapPHY:  []byte{0x22, 0x70, 0x4e, 0x92, 0x0d, 0x01, 0xf3, 0x0e, 0x4e, 0x3f, 0x00},
		EHTCapPHY: []byte{0xe8, 0x01, 0x01, 0x7e, 0x18, 0x60, 0x08, 0x12, 0x00},
	}}

	radio1 := OpenSohoRadio{Name: "radio1", Phy: "phy0", Band: "5g"}
	radio1.Caps = RadioCaps{"5g": {
		HTCapa:    0x9ff,
		VHTCapa:   0x339a79f6,
		HECapPHY:  []byte{0x0c, 0x20, 0x4e, 0x92, 0x6f, 0x12, 0xaf, 0xd4, 0x00, 0x0c, 0x00},
		EHTCapPHY: []byte{0xe8, 0x0d, 0x12, 0x7e, 0x28, 0x60, 0x18, 0x36, 0x00},
	}}

	radio2 := OpenSohoRadio{Name: "radio2", Phy: "phy0", Band: "6g"}
	radio2.Caps = RadioCaps{"6g": {
		HECapPHY:  []byte{0x0c, 0x20, 0x4e, 0x92, 0x6f, 0x12, 0xaf, 0xd4, 0x00, 0x0c, 0x00},
		EHTCapPHY: []byte{0xea, 0x6d, 0x92, 0x7e, 0x28, 0x60, 0x08, 0x7e, 0x00},
	}}

	data := OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio0, radio1, radio2}}
	handleOpenSohoMonitoring(app, d, data, false)

	get := func(idx int) []string {
		recs, err := app.FindAllRecords("radio_ht_modes", dbx.HashExp{"device": d.Id, "radio": idx})
		assert.Nil(t, err)
		if !assert.Equal(t, 1, len(recs)) {
			return nil
		}
		return recs[0].GetStringSlice("ht_modes")
	}

	assert.ElementsMatch(t, []string{"HT20", "HT40", "HE20", "HE40", "EHT20", "EHT40"}, get(0))
	assert.ElementsMatch(t, []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160",
		"HE20", "HE40", "HE80", "HE160", "EHT20", "EHT40", "EHT80", "EHT160"}, get(1))
	// 6 GHz: no HT20 despite the shared union carrying it, and EHT320 that the
	// union's max_width-160 summary can't express.
	assert.ElementsMatch(t, []string{"HE20", "HE40", "HE80", "HE160",
		"EHT20", "EHT40", "EHT80", "EHT160", "EHT320"}, get(2))
}

func TestUpdateInterface(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)

	// Add a vlan
	v := core.NewRecord(vlancollection)
	v.Set("name", "wan")
	err := app.Save(v)
	assert.Equal(t, nil, err)

	// Add a wifi
	{
		w := core.NewRecord(wificollection)
		w.Id = "somethingabcdef"
		w.Set("ssid", "OpenWRT1")
		w.Set("key", "the_key")
		w.Set("ieee80211r", true)
		w.Set("encryption", "the_encryption")
		err = app.Save(w)
		assert.Equal(t, nil, err)
	}

	// Add a second wifi
	{
		w := core.NewRecord(wificollection)
		w.Id = "fffffffffffffff"
		w.Set("ssid", "OpenWRT2")
		w.Set("key", "the_key")
		w.Set("ieee80211r", true)
		w.Set("encryption", "the_encryption")
		err = app.Save(w)
		assert.Equal(t, nil, err)
	}

	// Send a first record
	interfacesCollection := setupInterfacesCollection(t, app)
	w2 := Wireless{SSID: "OpenWRT1", Frequency: 2430}
	iface := Interface{MAC: "aa:bb:cc:dd:ee", Type: "Wireless", Name: "phy1-ap0", Wireless: &w2}
	deviceId := "something"
	err = updateInterface(app, iface, deviceId, interfacesCollection)
	assert.Equal(t, nil, err)

	// Verify the initial record
	interfaces, err := app.FindAllRecords("interfaces")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(interfaces))
	assert.Equal(t, "aa:bb:cc:dd:ee", interfaces[0].GetString("mac_address"))
	assert.Equal(t, "somethingabcdef", interfaces[0].GetString("wifi")) // Make this a reference>
	assert.Equal(t, "phy1-ap0", interfaces[0].GetString("interface"))
	assert.Equal(t, "2.4", interfaces[0].GetString("band"))
	// PocketBase fills "created" and "updated" from two separate clock reads,
	// so on an unlucky millisecond boundary they differ. Use the value
	// "updated" got on insert as the baseline for "record was not touched".
	updated := interfaces[0].GetString("updated")
	inserted := updated

	// Send another, identical record
	err = updateInterface(app, iface, deviceId, interfacesCollection)

	interfaces, err = app.FindAllRecords("interfaces")
	assert.Equal(t, nil, err)
	updated = interfaces[0].GetString("updated")
	assert.Equal(t, inserted, updated)

	time.Sleep(1 * time.Millisecond)
	{
		// Update the frequency, but in the same frequency band
		w3 := Wireless{SSID: "OpenWRT1", Frequency: 2472}
		iface3 := Interface{MAC: "aa:bb:cc:dd:ee", Type: "Wireless", Name: "phy1-ap0", Wireless: &w3}
		err = updateInterface(app, iface3, deviceId, interfacesCollection)

		interfaces, err = app.FindAllRecords("interfaces")
		assert.Equal(t, nil, err)
		updated = interfaces[0].GetString("updated")
		// Record should not be updated
		assert.Equal(t, inserted, updated)
	}
	time.Sleep(1 * time.Millisecond)
	{
		// Update the mac
		w3 := Wireless{SSID: "OpenWRT1", Frequency: 2472}
		iface3 := Interface{MAC: "00:bb:cc:dd:ee", Type: "Wireless", Name: "phy1-ap0", Wireless: &w3}
		err = updateInterface(app, iface3, deviceId, interfacesCollection)

		interfaces, err = app.FindAllRecords("interfaces")
		assert.Equal(t, nil, err)
		updated = interfaces[0].GetString("updated")
		mac := interfaces[0].GetString("mac_address")
		// Record should be updated
		assert.NotEqual(t, inserted, updated)
		assert.Equal(t, "00:bb:cc:dd:ee", mac)
	}
	time.Sleep(1 * time.Millisecond)
	{
		// Update the SSID
		w3 := Wireless{SSID: "OpenWRT2", Frequency: 2472}
		iface3 := Interface{MAC: "00:bb:cc:dd:ee", Type: "Wireless", Name: "phy1-ap0", Wireless: &w3}
		err = updateInterface(app, iface3, deviceId, interfacesCollection)

		interfaces, err = app.FindAllRecords("interfaces")
		assert.Equal(t, nil, err)
		updated2 := interfaces[0].GetString("updated")
		mac := interfaces[0].GetString("mac_address")
		ssid := interfaces[0].GetString("wifi")
		// Record should be updated
		assert.NotEqual(t, inserted, updated2)
		assert.NotEqual(t, updated, updated2)
		assert.Equal(t, "00:bb:cc:dd:ee", mac)
		assert.Equal(t, "fffffffffffffff", ssid)
	}
}

func TestUpdateLastSeen(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	collection := core.NewBaseCollection("devices")
	collection.Fields.Add(&core.DateField{Name: "last_seen"})
	collection.Fields.Add(&core.SelectField{Name: "health_status", MaxSelect: 1, Values: []string{"unknown", "healthy", "critical"}})
	collection.Fields.Add(&core.TextField{Name: "ip_address"})
	err = app.Save(collection)
	assert.Nil(t, err)

	m := core.NewRecord(collection)
	m.Id = "testaidalongera"
	m.Set("health_status", "unknown")
	m.Set("ip_address", "0.0.0.0")
	assert.Equal(t, m.GetDateTime("last_seen"), types.DateTime{})
	err = app.Save(m)
	assert.Equal(t, err, nil)
	event := core.RequestEvent{}
	event.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	event.Request.RemoteAddr = "200.200.100.100:12345"
	event.App = app
	assert.Equal(t, "200.200.100.100", event.RealIP())

	updateLastSeen(&event, m)
	assert.NotEqual(t, m.GetDateTime("last_seen"), types.DateTime{})
	assert.WithinDuration(t, m.GetDateTime("last_seen").Time(), types.NowDateTime().Time(), 1*time.Second, "Last Seen should be updated")
	record, err := app.FindRecordById("devices", "testaidalongera")
	assert.Equal(t, "healthy", m.GetString("health_status"))
	assert.Equal(t, "200.200.100.100", m.GetString("ip_address"))

	// The record is newer than 60 seconds, so should remain healthy
	now := types.NowDateTime()
	now = now.Add(59 * time.Second)
	updateDeviceHealth(app, now)
	record, err = app.FindRecordById("devices", "testaidalongera")
	assert.Equal(t, err, nil)
	assert.Equal(t, "healthy", record.GetString("health_status"))
	assert.Equal(t, "200.200.100.100", m.GetString("ip_address"), "should not be updated")

	// The record should have been updated to unhealthy
	now = now.Add(2 * time.Second)
	updateDeviceHealth(app, now)
	record, err = app.FindRecordById("devices", "testaidalongera")
	assert.Equal(t, err, nil)
	assert.Equal(t, "unhealthy", record.GetString("health_status"))
	assert.Equal(t, "200.200.100.100", m.GetString("ip_address"), "should not be updated")
}

func TestFailedAuthenticationBlocksDevice(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	collection := core.NewBaseCollection("devices")
	collection.Fields.Add(&core.TextField{Name: "name"})
	collection.Fields.Add(&core.TextField{Name: "key"})
	collection.Fields.Add(&core.TextField{Name: "uuid"})
	collection.Fields.Add(&core.DateField{Name: "last_seen"})
	collection.Fields.Add(&core.SelectField{Name: "health_status", MaxSelect: 1, Values: []string{"unknown", "healthy", "critical", "unhealthy", "blocked"}})
	collection.Fields.Add(&core.TextField{Name: "ip_address"})
	assert.Nil(t, app.Save(collection))

	key := "0123456789abcdef0123456789abcdef"
	pbID, err := hexToPocketBaseID(key)
	assert.Nil(t, err)
	d := core.NewRecord(collection)
	d.Id = pbID
	d.Set("name", "ap1")
	d.Set("key", key)
	d.Set("uuid", "11111111-2222-3333-4444-555555555555")
	d.Set("health_status", "unhealthy")
	d.Set("ip_address", "10.0.0.1")
	assert.Nil(t, app.Save(d))

	request := func(uuid string, key string) (*core.Record, error) {
		event := core.RequestEvent{}
		event.App = app
		event.Request = httptest.NewRequest(http.MethodGet, "/controller/checksum/"+uuid+"/?key="+key, nil)
		event.Request.RemoteAddr = "200.200.100.100:12345"
		event.Request.SetPathValue("device_uuid", uuid)
		return getDeviceRecord(&event, key)
	}
	health := func() string {
		r, err := app.FindRecordById("devices", pbID)
		assert.Nil(t, err)
		return r.GetString("health_status")
	}

	for _, badKey := range []string{
		"tooshort",
		"fedcba9876543210fedcba9876543210", // valid format, other device
		"0123456789abcdef0123456789abcdee", // same pb id, wrong key
	} {
		d.Set("health_status", "unhealthy")
		assert.Nil(t, app.Save(d))

		record, err := request(d.GetString("uuid"), badKey)
		assert.Nil(t, record)
		assert.NotNil(t, err)
		assert.Equal(t, "blocked", health(), badKey)
		r, _ := app.FindRecordById("devices", pbID)
		assert.WithinDuration(t, time.Now(), r.GetDateTime("last_seen").Time(), time.Second)
		assert.Equal(t, "10.0.0.1", r.GetString("ip_address"), "unauthenticated request must not update the ip")
	}

	// Still blocked while it keeps checking in; unhealthy once it stops
	updateDeviceHealth(app, types.NowDateTime().Add(30*time.Second))
	assert.Equal(t, "blocked", health())
	updateDeviceHealth(app, types.NowDateTime().Add(61*time.Second))
	assert.Equal(t, "unhealthy", health())

	// An unknown uuid with a bad key touches nothing
	_, err = request("unknown-uuid", "tooshort")
	assert.NotNil(t, err)
	assert.Equal(t, "unhealthy", health())

	// The right key authenticates and makes it healthy again
	record, err := request(d.GetString("uuid"), key)
	assert.Nil(t, err)
	assert.NotNil(t, record)
	assert.Equal(t, "healthy", health())
}

func TestExtractRadioNumber(t *testing.T) {
	tests := []struct {
		input       string
		expected    int
		expectError bool
	}{
		{"phy1-ap0", 1, false},
		{"phy0-ap0", 0, false},
		{"phy2-ap3", 2, false},
		{"wl0-ap0", 0, false},
		{"wl1-ap2", 1, false},
		// Multi-radio wiphy (e.g. MediaTek MT7996): the radio index follows
		// the phy index.
		{"phy0.0-ap0", 0, false},
		{"phy0.1-ap0", 1, false},
		{"phy0.2-ap0", 2, false},
		{"phy0.10-ap0", 10, false},
		// A second wiphy means the radio index no longer matches the number
		// after the dot, so refuse to guess.
		{"phy1.0-ap0", 0, true},
		{"phy1.2-ap0", 0, true},
		{"wl1.2-ap0", 0, true},
		{"invalid-string", 0, true}, // error case
		{"phy0.2", 0, true},         // no interface suffix
		{"phy0.-ap0", 0, true},
	}

	for _, tt := range tests {
		result, err := extractRadioNumber(tt.input)
		assert.Equal(t, err != nil, tt.expectError, tt.input)
		assert.Equal(t, result, tt.expected, tt.input)
	}
}

func TestFrequencyToBand(t *testing.T) {
	tests := []struct {
		input    int
		expected string
	}{
		{2412, "2.4"},
		{2472, "2.4"},
		{5160, "5"},
		{5170, "5"},
		{5180, "5"},
		{5825, "5"},
		{5845, "5"},
		{5865, "5"},
		{5885, "5"},
		{5905, "unknown"}, // gap between the 5 GHz and 6 GHz bands
		{5935, "6"},
		{5955, "6"},
		{6975, "6"},
		{58320, "60"},
		{66960, "60"},
		{1000, "unknown"},
	}

	for _, tt := range tests {
		result := frequencyToBand(tt.input)
		assert.Equal(t, result, tt.expected)
	}
}

func TestFrequencyToUciBand(t *testing.T) {
	tests := []struct {
		input    int
		expected string
	}{
		{2412, "2g"},
		{2472, "2g"},
		{5160, "5g"},
		{5170, "5g"},
		{5180, "5g"},
		{5825, "5g"},
		{5845, "5g"},
		{5865, "5g"},
		{5885, "5g"},
		{5905, ""}, // gap between the 5 GHz and 6 GHz bands
		{5935, "6g"},
		{5955, "6g"},
		{6975, "6g"},
		{58320, "60g"},
		{66960, "60g"},
		{1000, ""},
	}

	for _, tt := range tests {
		result := frequencyToUciBand(tt.input)
		assert.Equal(t, result, tt.expected)
	}
}

// setupRadioFlagsApp builds a device whose config is applied, plus the radio
// collections, for the current/complete tests below.
func setupRadioFlagsApp(t *testing.T) (core.App, *core.Record, *core.Collection, *core.Collection) {
	app, _ := tests.NewTestApp()
	devicecollection := core.NewBaseCollection("devices")
	devicecollection.Fields.Add(&core.SelectField{
		Name:      "config_status",
		MaxSelect: 1,
		Values: []string{
			records.ConfigStatusApplied,
			records.ConfigStatusModified,
			records.ConfigStatusError,
			records.ConfigStatusDeactivating,
			records.ConfigStatusDeactivated,
		},
	})
	assert.Nil(t, app.Save(devicecollection))
	radiocollection := setupRadioCollection(t, app, devicecollection)
	freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("config_status", records.ConfigStatusApplied)
	assert.Nil(t, app.Save(d))
	return app, d, radiocollection, freqcollection
}

// A spool file the agent replayed describes a past moment. It may not disable a
// radio, invent one, or rewrite what the radio is doing now.
func TestUpdateRadiosIgnoresStaleReport(t *testing.T) {
	app, d, _, _ := setupRadioFlagsApp(t)

	live := map[int]Radio{
		0: {Frequency: 2412, Channel: 1, TxPower: 20},
		1: {Frequency: 5180, Channel: 36, TxPower: 23},
	}
	updateRadios(d, app, live, true, true)

	radio1, err := app.FindFirstRecordByData("radios", "radio", "1")
	assert.Nil(t, err)
	assert.True(t, radio1.GetBool("enabled"))

	// A stale report that has lost radio1 and claims a radio2 that never was.
	stale := map[int]Radio{
		0: {Frequency: 2417, Channel: 2, TxPower: 11},
		2: {Frequency: 5955, Channel: 1, TxPower: 23},
	}
	updateRadios(d, app, stale, false, true)

	radio1, err = app.FindFirstRecordByData("radios", "radio", "1")
	assert.Nil(t, err)
	assert.True(t, radio1.GetBool("enabled"), "a replayed report must not disable a radio")

	radio0, err := app.FindFirstRecordByData("radios", "radio", "0")
	assert.Nil(t, err)
	assert.Equal(t, 20, radio0.GetInt("tx_power"), "a replayed report must not rewrite tx power")

	count, err := app.CountRecords("radios")
	assert.Nil(t, err)
	assert.Equal(t, int64(2), count, "a replayed report must not create a radio")
}

// The interface list only shows radios with an AP up, so a radio missing there
// is not a radio gone. Only the OpenSoho dump enumerates every wifi-device.
func TestUpdateRadiosIncompleteReportKeepsRadio(t *testing.T) {
	app, d, _, _ := setupRadioFlagsApp(t)

	full := map[int]Radio{
		0: {Frequency: 2412, Channel: 1, TxPower: 20},
		2: {Frequency: 5955, Channel: 1, TxPower: 23},
	}
	updateRadios(d, app, full, true, true)

	// radio2's AP is down, so the interface-derived report has only radio0.
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 20}}, true, false)

	radio2, err := app.FindFirstRecordByData("radios", "radio", "2")
	assert.Nil(t, err)
	assert.True(t, radio2.GetBool("enabled"), "an incomplete report must not disable a radio")

	// The dump says the same thing, and that one counts.
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 20}}, true, true)

	radio2, err = app.FindFirstRecordByData("radios", "radio", "2")
	assert.Nil(t, err)
	assert.False(t, radio2.GetBool("enabled"))
}

// A band the radio does not advertise would otherwise stick forever: the BT8's
// 6 GHz radio came out stored as 2.4, which capped its htmode at EHT20.
func TestUpdateRadiosCorrectsContradictedBand(t *testing.T) {
	app, d, radiocollection, freqcollection := setupRadioFlagsApp(t)
	htcollection := setupRadioHtModesCollection(t, app, d.Collection())

	// radio2 advertises 6 GHz only.
	for _, freq := range []int{5955, 5975, 5995} {
		f := core.NewRecord(freqcollection)
		f.Set("device", d.Id)
		f.Set("radio", 2)
		f.Set("channel", 1)
		f.Set("frequency", freq)
		assert.Nil(t, app.Save(f))
	}
	h := core.NewRecord(htcollection)
	h.Set("device", d.Id)
	h.Set("radio", 2)
	h.Set("ht_modes", []string{"HE20", "HE40", "HE80", "EHT20", "EHT40", "EHT80"})
	assert.Nil(t, app.Save(h))

	radio := core.NewRecord(radiocollection)
	radio.Set("device", d.Id)
	radio.Set("radio", 2)
	radio.Set("band", "2.4")
	radio.Set("auto_frequency", true)
	radio.Set("enabled", true)
	radio.Set("tx_power_mode", "auto")
	assert.Nil(t, app.Save(radio))

	assert.Equal(t, `
config wifi-device 'radio2'
        option channel 'auto'
        option band '2g'
        option htmode 'EHT20'
`, generateRadioConfig(app, radio, ""), "the reported symptom")

	updateRadios(d, app, map[int]Radio{2: {Band: "6"}}, true, true)

	radio, err := app.FindFirstRecordByData("radios", "radio", "2")
	assert.Nil(t, err)
	assert.Equal(t, "6", radio.GetString("band"))
	assert.Equal(t, `
config wifi-device 'radio2'
        option channel 'auto'
        list hostapd_options 'acs_exclude_6ghz_non_psc=1'
        option band '6g'
        option htmode 'EHT80'
`, generateRadioConfig(app, radio, ""))
}

// An idle radio sits on the world regulatory domain, which has no 6 GHz rules,
// so the BT8's 6 GHz radio reports an empty freqlist. That must not wipe the
// rows it reported when it was up - they are the evidence its band rests on.
func TestHandleOpenSohoMonitoringKeepsFrequenciesOnEmptyList(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	var radio2 OpenSohoRadio
	radio2.Name = "radio2"
	radio2.Band = "6g"
	radio2.FreqList.Results = []IwinfoFreq{
		{Channel: 1, MHz: 5955},
		{Channel: 5, MHz: 5975},
	}
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio2}}, true)

	recs, err := app.FindAllRecords("radio_frequencies", dbx.HashExp{"device": d.Id, "radio": 2})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(recs))

	// The radio goes idle and can no longer see its own band.
	radio2.FreqList.Results = nil
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio2}}, true)

	recs, err = app.FindAllRecords("radio_frequencies", dbx.HashExp{"device": d.Id, "radio": 2})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(recs), "an empty freqlist must not wipe the stored frequencies")
}

// A radio that has never advertised a frequency has nothing backing its stored
// band, so the device's wins. Without this a wrong band deadlocks: no SSID
// reaches the radio, so it never comes up to advertise anything.
func TestUpdateRadiosCorrectsBandWithoutFrequencies(t *testing.T) {
	app, d, radiocollection, _ := setupRadioFlagsApp(t)

	radio := core.NewRecord(radiocollection)
	radio.Set("device", d.Id)
	radio.Set("radio", 2)
	radio.Set("band", "2.4")
	radio.Set("auto_frequency", true)
	radio.Set("enabled", true)
	radio.Set("tx_power_mode", "auto")
	assert.Nil(t, app.Save(radio))

	updateRadios(d, app, map[int]Radio{2: {Band: "6"}}, true, true)

	radio, err := app.FindFirstRecordByData("radios", "radio", "2")
	assert.Nil(t, err)
	assert.Equal(t, "6", radio.GetString("band"))
}

// A band the radio does advertise is the user's to pick, so it stays.
func TestUpdateRadiosKeepsSupportedBand(t *testing.T) {
	app, d, radiocollection, freqcollection := setupRadioFlagsApp(t)

	// A switchable radio advertising both bands, pinned by the user to 2.4.
	for _, freq := range []int{2412, 2437, 5180} {
		f := core.NewRecord(freqcollection)
		f.Set("device", d.Id)
		f.Set("radio", 0)
		f.Set("channel", 1)
		f.Set("frequency", freq)
		assert.Nil(t, app.Save(f))
	}
	radio := core.NewRecord(radiocollection)
	radio.Set("device", d.Id)
	radio.Set("radio", 0)
	radio.Set("band", "2.4")
	radio.Set("auto_frequency", true)
	radio.Set("enabled", true)
	radio.Set("tx_power_mode", "auto")
	assert.Nil(t, app.Save(radio))

	updateRadios(d, app, map[int]Radio{0: {Band: "5"}}, true, true)

	radio, err := app.FindFirstRecordByData("radios", "radio", "0")
	assert.Nil(t, err)
	assert.Equal(t, "2.4", radio.GetString("band"))
}

func TestUpdateRadios(t *testing.T) {
	radios := make(map[int]Radio)
	radios[0] = Radio{Frequency: 2412, Channel: 1, HTmode: "HT20", TxPower: 23}
	radios[1] = Radio{Frequency: 5200, Channel: 40, HTmode: "HT40", TxPower: 19}
	app, _ := tests.NewTestApp()

	// Create devices collection
	devicecollection := core.NewBaseCollection("devices")
	devicecollection.Fields.Add(&core.SelectField{
		Name:      "config_status",
		MaxSelect: 1,
		Values: []string{
			records.ConfigStatusApplied,
			records.ConfigStatusModified,
			records.ConfigStatusError,
			records.ConfigStatusDeactivating,
			records.ConfigStatusDeactivated,
		},
	})
	err := app.Save(devicecollection)
	assert.Equal(t, err, nil)

	setupRadioCollection(t, app, devicecollection)

	// Add a dummy radio. The enabled flag is only tracked while the device's
	// config is applied.
	d := core.NewRecord(devicecollection)
	d.Set("config_status", records.ConfigStatusApplied)
	app.Save(d)

	updateRadios(d, app, radios, true, true)
	radiocount, err := app.CountRecords("radios")
	assert.Equal(t, err, nil)
	assert.Equal(t, int64(2), radiocount, "Both radios should have been added")
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 0)
		assert.Equal(t, r.GetInt("frequency"), 2412)
		assert.Equal(t, r.GetBool("enabled"), true)
		assert.Equal(t, r.GetString("device"), d.GetString("id"))
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "1")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 1)
		assert.Equal(t, r.GetInt("frequency"), 5200)
		assert.Equal(t, r.GetBool("enabled"), true)
		assert.Equal(t, r.GetString("device"), d.GetString("id"))
	}
	// Now do this again but only a partial update should happen
	radios[0] = Radio{Frequency: 2417, Channel: 1, HTmode: "HT20", TxPower: 23}
	radios[1] = Radio{Frequency: 5180, Channel: 40, HTmode: "HT40", TxPower: 19}
	radios[2] = Radio{Frequency: 5955, Channel: 100, HTmode: "HT40", TxPower: 19}
	updateRadios(d, app, radios, true, true)
	radiocount, err = app.CountRecords("radios")
	assert.Equal(t, err, nil)
	assert.Equal(t, int64(3), radiocount, "Only the new radio should be added")
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 0)
		assert.Equal(t, r.GetInt("frequency"), 2412)
		assert.Equal(t, r.GetBool("enabled"), true)
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "1")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 1)
		assert.Equal(t, r.GetInt("frequency"), 5200)
		assert.Equal(t, r.GetBool("enabled"), true)
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "2")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 2)
		assert.Equal(t, r.GetInt("frequency"), 5955)
		assert.Equal(t, r.GetBool("enabled"), true)
	}

	radios2 := make(map[int]Radio)
	radios2[0] = Radio{Frequency: 2417, Channel: 1, HTmode: "HT20", TxPower: 23}
	radios2[2] = Radio{Frequency: 5955, Channel: 100, HTmode: "HT40", TxPower: 19}
	fmt.Println("---------------")
	// If a radio is not in the list, it is disabled. Mark it so in the DB
	updateRadios(d, app, radios2, true, true)
	radiocount, err = app.CountRecords("radios")
	assert.Equal(t, err, nil)
	assert.Equal(t, int64(3), radiocount, "Disabled radio should not be removed")
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 0)
		assert.Equal(t, r.GetInt("frequency"), 2412)
		assert.Equal(t, r.GetBool("enabled"), true)
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "1")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 1)
		assert.Equal(t, r.GetInt("frequency"), 5200)
		assert.Equal(t, r.GetBool("enabled"), false)
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "2")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 2)
		assert.Equal(t, r.GetInt("frequency"), 5955)
		assert.Equal(t, r.GetBool("enabled"), true)
	}

	fmt.Println("---------------")
	// Re-add the disabled radio and verify it is marked as enabled again
	radios2[0] = Radio{Frequency: 2417, Channel: 1, HTmode: "HT20", TxPower: 23}
	radios2[1] = Radio{Frequency: 5180, Channel: 40, HTmode: "HT40", TxPower: 19}
	radios2[2] = Radio{Frequency: 5955, Channel: 100, HTmode: "HT40", TxPower: 19}
	updateRadios(d, app, radios2, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 0)
		assert.Equal(t, r.GetInt("frequency"), 2412)
		assert.Equal(t, r.GetBool("enabled"), true)
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "1")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 1)
		assert.Equal(t, r.GetInt("frequency"), 5200)
		assert.Equal(t, r.GetBool("enabled"), true)
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "2")
		assert.Equal(t, err, nil)
		assert.Equal(t, r.GetInt("radio"), 2)
		assert.Equal(t, r.GetInt("frequency"), 5955)
		assert.Equal(t, r.GetBool("enabled"), true)
	}
}

func TestUpdateRadiosKeepsEnabledWhileConfigNotApplied(t *testing.T) {
	app, _ := tests.NewTestApp()

	devicecollection := core.NewBaseCollection("devices")
	devicecollection.Fields.Add(&core.SelectField{
		Name:      "config_status",
		MaxSelect: 1,
		Values: []string{
			records.ConfigStatusApplied,
			records.ConfigStatusModified,
			records.ConfigStatusError,
			records.ConfigStatusDeactivating,
			records.ConfigStatusDeactivated,
		},
	})
	assert.Equal(t, nil, app.Save(devicecollection))

	setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("config_status", records.ConfigStatusApplied)
	assert.Equal(t, nil, app.Save(d))

	// Config applied: both reported radios are created enabled.
	updateRadios(d, app, map[int]Radio{
		0: {Frequency: 2412, Channel: 1, TxPower: 23},
		1: {Frequency: 5200, Channel: 40, TxPower: 19},
	}, true, true)

	// The user just changed the config, wait until it is applied again
	d.Set("config_status", records.ConfigStatusModified)
	assert.Equal(t, nil, app.Save(d))

	updateRadios(d, app, map[int]Radio{
		0: {Frequency: 2412, Channel: 1, TxPower: 25},
		2: {Frequency: 5955, Channel: 100, TxPower: 19},
	}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "1")
		assert.Equal(t, nil, err)
		assert.Equal(t, true, r.GetBool("enabled"), "radio missing from an unapplied report must stay enabled")
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, true, r.GetBool("enabled"))
		assert.Equal(t, 25, r.GetInt("tx_power"), "tx_power telemetry keeps flowing while the config is pending")
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "2")
		assert.Equal(t, nil, err)
		assert.Equal(t, true, r.GetBool("enabled"), "a radio unseen before is still created enabled")
	}

	// Should not be applied, since the config is still not applied
	r0, err := app.FindFirstRecordByData("radios", "radio", "0")
	assert.Equal(t, nil, err)
	r0.Set("enabled", false)
	assert.Equal(t, nil, app.Save(r0))

	// The device still reports radio 0 as up (it hasn't applied the new
	// config yet); that must not re-enable it while config_status is
	// "modified".
	updateRadios(d, app, map[int]Radio{
		0: {Frequency: 2412, Channel: 1, TxPower: 25},
		1: {Frequency: 5200, Channel: 40, TxPower: 19},
		2: {Frequency: 5955, Channel: 100, TxPower: 19},
	}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, false, r.GetBool("enabled"), "a pending disable must not be reverted before the config is applied")
	}

	// Config is applied, the monitoring changes should be applied again
	d.Set("config_status", records.ConfigStatusApplied)
	assert.Equal(t, nil, app.Save(d))
	updateRadios(d, app, map[int]Radio{
		0: {Frequency: 2412, Channel: 1, TxPower: 25},
		2: {Frequency: 5955, Channel: 100, TxPower: 19},
	}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, true, r.GetBool("enabled"))
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "1")
		assert.Equal(t, nil, err)
		assert.Equal(t, false, r.GetBool("enabled"), "once applied, the report reconciles enabled again")
	}
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "2")
		assert.Equal(t, nil, err)
		assert.Equal(t, true, r.GetBool("enabled"))
	}
}

// updateRadios(, true, true) is the internal path monitoring reports come through
// (app.Save, no RecordRequestEvent); only the OnRecordUpdateRequest("radios")
// hook is wired to flip a device to "modified". This guards against that
// wiring accidentally widening to cover the internal saves too, which would
// reintroduce the race commit 0d48567 fixed.
func TestUpdateRadiosDoesNotMarkDeviceModified(t *testing.T) {
	app, _ := tests.NewTestApp()

	devicecollection := core.NewBaseCollection("devices")
	devicecollection.Fields.Add(&core.SelectField{
		Name:      "config_status",
		MaxSelect: 1,
		Values: []string{
			records.ConfigStatusApplied,
			records.ConfigStatusModified,
			records.ConfigStatusError,
			records.ConfigStatusDeactivating,
			records.ConfigStatusDeactivated,
		},
	})
	assert.Nil(t, app.Save(devicecollection))

	setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("config_status", records.ConfigStatusApplied)
	assert.Nil(t, app.Save(d))

	// Create radio 0, then report it again with a changed tx_power: a
	// config-affecting field, but reported via the monitoring path.
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 19}}, true, true)
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 23}}, true, true)

	record, err := app.FindRecordById("devices", d.Id)
	assert.Nil(t, err)
	assert.Equal(t, records.ConfigStatusApplied, record.GetString("config_status"))
}

func TestUpdateRadiosTxPower(t *testing.T) {
	app, _ := tests.NewTestApp()

	devicecollection := core.NewBaseCollection("devices")
	assert.Equal(t, nil, app.Save(devicecollection))
	setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Equal(t, nil, app.Save(d))

	// A new radio records the reported dBm and defaults to auto mode.
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 23}}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, "auto", r.GetString("tx_power_mode"))
		assert.Equal(t, 23, r.GetInt("tx_power"))
	}

	// Rows created before tx_power_mode became required hold an empty value that
	// fails validation on save. Force that stale state and verify updateRadios
	// self-heals it to auto and still stores the reported power.
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		_, err = app.DB().NewQuery("UPDATE radios SET tx_power_mode = '' WHERE id = {:id}").
			Bind(dbx.Params{"id": r.Id}).Execute()
		assert.Equal(t, nil, err)
	}
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 23}}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, "auto", r.GetString("tx_power_mode"))
		assert.Equal(t, 23, r.GetInt("tx_power"))
	}

	// A later report in auto mode updates tx_power to the new value.
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 20}}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, 20, r.GetInt("tx_power"))
	}

	// A radio the user pinned in dBm mode is never overwritten by monitoring.
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		r.Set("tx_power_mode", "dBm")
		r.Set("tx_power", 14)
		assert.Equal(t, nil, app.Save(r))
	}
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 30}}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, "dBm", r.GetString("tx_power_mode"))
		assert.Equal(t, 14, r.GetInt("tx_power"))
	}

	// A radio reporting no power (0) leaves the stored value untouched.
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		r.Set("tx_power_mode", "auto")
		r.Set("tx_power", 18)
		assert.Equal(t, nil, app.Save(r))
	}
	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 0}}, true, true)
	{
		r, err := app.FindFirstRecordByData("radios", "radio", "0")
		assert.Equal(t, nil, err)
		assert.Equal(t, 18, r.GetInt("tx_power"))
	}
}

// A disabled radio reports frequency 0.
// That's not a valid frequency, but it should not fail the record from saving
func TestUpdateRadiosWithoutFrequency(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	updateRadios(d, app, map[int]Radio{0: {Frequency: 0, Channel: 0, TxPower: 0}}, true, true)

	radiocount, err := app.CountRecords("radios")
	assert.Nil(t, err)
	assert.Equal(t, int64(1), radiocount, "the radio should still be recorded")

	r, err := app.FindFirstRecordByData("radios", "radio", "0")
	assert.Nil(t, err)
	assert.Equal(t, "", r.GetString("frequency"))
	assert.Equal(t, "auto", r.GetString("tx_power_mode"))
}

func TestUpdateRadiosNilIsNop(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	updateRadios(d, app, map[int]Radio{0: {Frequency: 2412, Channel: 1, TxPower: 20}}, true, true)
	radiocount, err := app.CountRecords("radios")
	assert.Nil(t, err)
	assert.Equal(t, int64(1), radiocount)

	// Should not change anything
	updateRadios(d, app, nil, true, true)

	radiocount, err = app.CountRecords("radios")
	assert.Nil(t, err)
	assert.Equal(t, int64(1), radiocount, "a nil report must not touch any radio")

	r, err := app.FindFirstRecordByData("radios", "radio", "0")
	assert.Nil(t, err)
	assert.Equal(t, true, r.GetBool("enabled"))
}

func TestUpdateRadiosRaisesNumRadios(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	devicecollection := core.NewBaseCollection("devices")
	zero := 0.0
	devicecollection.Fields.Add(&core.NumberField{
		Name:    "numradios",
		Min:     &zero,
		OnlyInt: true,
	})
	assert.Nil(t, app.Save(devicecollection))
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("numradios", 1)
	assert.Nil(t, app.Save(d))

	twoRadios := OpenSohoData{
		Type: "OpenSoho",
		Radios: []OpenSohoRadio{
			{Name: "radio0", Disabled: "0", Info: IwinfoInfo{Frequency: 2412, Channel: 1, TxPower: 20}},
			{Name: "radio1", Disabled: "0", Info: IwinfoInfo{Frequency: 5200, Channel: 40, TxPower: 20}},
		},
	}

	// Two radios are detected, so numradios should be raised from 1 to 2.
	handleOpenSohoMonitoring(app, d, twoRadios, false)

	d, err = app.FindRecordById("devices", d.Id)
	assert.Nil(t, err)
	assert.Equal(t, 2, d.GetInt("numradios"), "numradios should be raised to match the detected radios")

	// A later report with fewer radios (e.g. one temporarily went missing)
	// must not lower numradios again.
	oneRadio := OpenSohoData{
		Type:   "OpenSoho",
		Radios: []OpenSohoRadio{twoRadios.Radios[0]},
	}
	handleOpenSohoMonitoring(app, d, oneRadio, false)

	d, err = app.FindRecordById("devices", d.Id)
	assert.Nil(t, err)
	assert.Equal(t, 2, d.GetInt("numradios"), "numradios must not be lowered")
}

func TestFrequencyToChannel(t *testing.T) {
	tests := []struct {
		freq            int
		expectedChannel int
		expectedOk      bool
	}{
		{2412, 1, true}, // 2.4 GHz
		{2437, 6, true},
		{2484, 14, true},
		{5160, 32, true}, // 5 GHz
		{5170, 34, true}, // arithmetic only: 34 isn't a real allocated channel
		{5180, 36, true},
		{5200, 40, true},
		{5500, 100, true},
		{5825, 165, true},
		{5845, 169, true},
		{5865, 173, true},
		{5885, 177, true},
		{5895, 0, false}, // band "5" but past the last channel center
		{5935, 2, true},  // 6 GHz channel 2, below the 5950+5n grid
		{5945, 0, false}, // band "6" but in the gap before channel 1
		{5955, 1, true},
		{6110, 32, true},
		{7115, 233, true},
		{58320, 1, true}, // 60 GHz
		{60480, 2, true},
		{62640, 3, true},
		{64800, 4, true},
		{66960, 5, true},
		{69120, 6, true},
		{72000, 0, false}, // Invalid
	}

	for _, tt := range tests {
		result, ok := frequencyToChannel(tt.freq)
		assert.Equal(t, ok, tt.expectedOk, tt.freq)
		assert.Equal(t, result, tt.expectedChannel, tt.freq)
	}
}

func TestGenerateHostnameConfig(t *testing.T) {
	app, _ := tests.NewTestApp()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	d := core.NewRecord(devicecollection)

	check := func(name, wantHostname string) {
		t.Helper()
		d.Set("name", name)
		assert.Contains(t, generateHostnameConfig(d), "option hostname '"+wantHostname+"'")
	}

	check("the_device1", "the-device1") // underscores → hyphens
	check("router", "router")
	check("my-device", "my-device")
	check("büro", "buro")           // Unicode → ASCII
	check("My Router", "My-Router") // spaces → hyphens
	check("-router-", "router")     // leading/trailing hyphens stripped
}

func TestGenerateOpenWispConfig(t *testing.T) {
	assert.Equal(t, generateOpenWispConfig(), `
config controller 'http'
        option enabled 'monitoring'
        option interval '30'
`)
}

func TestGenerateMonitoringConfig(t *testing.T) {
	assert.Equal(t, generateMonitoringConfig(), `
config monitoring 'monitoring'
        option interval '15'
        option monitored_interfaces '*'
        option max_retries '5'
        option required_memory '0.10'
`)
}

func TestGenerateUsteerConfig(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

	device := core.NewRecord(devicecollection)
	device.Set("name", "router")
	device.Set("health_status", "healthy")
	err = app.Save(device)
	assert.Nil(t, err)

	// No BSS-transition SSIDs → empty
	assert.Equal(t, "", generateUsteerConfig(device, app))

	// Add a wifi SSID without BSS transition
	wNoBss := core.NewRecord(wificollection)
	wNoBss.Set("ssid", "no-bss")
	wNoBss.Set("key", "password1")
	wNoBss.Set("encryption", "psk2+ccmp")
	wNoBss.Set("ieee80211r", true)
	wNoBss.Set("usteer", false)
	err = app.Save(wNoBss)
	assert.Nil(t, err)

	ap1 := core.NewRecord(wifiapscollection)
	ap1.Set("device", []string{device.Id})
	ap1.Set("wifi", wNoBss.Id)
	ap1.Set("band", []string{"2.4", "5"})
	err = app.Save(ap1)
	assert.Nil(t, err)

	assert.Equal(t, "", generateUsteerConfig(device, app))

	// Add a wifi SSID with BSS transition
	wBss := core.NewRecord(wificollection)
	wBss.Set("ssid", "bss-enabled")
	wBss.Set("key", "password2")
	wBss.Set("encryption", "psk2+ccmp")
	wBss.Set("ieee80211r", true)
	wBss.Set("usteer", true)
	err = app.Save(wBss)
	assert.Nil(t, err)

	ap2 := core.NewRecord(wifiapscollection)
	ap2.Set("device", []string{device.Id})
	ap2.Set("wifi", wBss.Id)
	ap2.Set("band", []string{"2.4", "5"})
	err = app.Save(ap2)
	assert.Nil(t, err)

	assert.Equal(t, `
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

        list ssid_list 'bss-enabled'
`, generateUsteerConfig(device, app))
}

func TestSshKeyConfig1(t *testing.T) {
	app, _ := tests.NewTestApp()
	collection := setupSshKeyCollection(t, app)

	key1 := core.NewRecord(collection)
	key1.Set("key", "ssh-key aaaaaa\r\n")
	err := app.Save(key1)
	assert.Equal(t, nil, err)

	key2 := core.NewRecord(collection)
	key2.Set("key", "ssh-key bbbbbb \n\r")
	err = app.Save(key2)
	assert.Equal(t, nil, err)

	key3 := core.NewRecord(collection)
	key3.Set("key", "ssh-key cccccc ")
	err = app.Save(key3)
	assert.Equal(t, nil, err)
	assert.Equal(t, "ssh-key aaaaaa\nssh-key bbbbbb\nssh-key cccccc\n", generateSshKeyConfig(app))
}

func TestSshKeyConfig2Empty(t *testing.T) {
	app, _ := tests.NewTestApp()
	setupSshKeyCollection(t, app)
	assert.Equal(t, "", generateSshKeyConfig(app))
}

func TestGenerateRadioConfig(t *testing.T) {
	app, _ := tests.NewTestApp()
	radiocollection := core.NewBaseCollection("radios")
	err := app.Save(radiocollection)
	assert.Equal(t, err, nil)
	record := core.NewRecord(radiocollection)
	record.Set("device", "something")
	record.Set("radio", "3")
	record.Set("channel", "5")
	record.Set("frequency", "5200")
	// With no tx_power_mode set the txpower option is omitted ("auto" is not
	// a valid UCI value; the driver chooses the power when unset).
	assert.Equal(t, generateRadioConfig(app, record, ""), `
config wifi-device 'radio3'
        option channel '40'
        option band '5g'
`)

	record.Set("auto_frequency", true)
	assert.Equal(t, generateRadioConfig(app, record, ""), `
config wifi-device 'radio3'
        option channel 'auto'
`)
	record.Set("htmode", "VHT20")
	assert.Equal(t, generateRadioConfig(app, record, ""), `
config wifi-device 'radio3'
        option channel 'auto'
        option htmode 'VHT20'
`)
	assert.Equal(t, generateRadioConfig(app, record, "FR"), `
config wifi-device 'radio3'
        option channel 'auto'
        option country 'FR'
        option htmode 'VHT20'
`)

	// dBm mode writes the configured value verbatim.
	record.Set("tx_power_mode", "dBm")
	record.Set("tx_power", 17)
	assert.Equal(t, generateRadioConfig(app, record, "FR"), `
config wifi-device 'radio3'
        option channel 'auto'
        option country 'FR'
        option htmode 'VHT20'
        option txpower '17'
`)
}

// TestGenerateRadioConfigBand checks that a specific (non-auto) frequency emits
// the matching UCI "band" option for every band, while an auto frequency falls
// back to the band field (and omits the option when that is unset).
func TestGenerateRadioConfigBand(t *testing.T) {
	app, _ := tests.NewTestApp()
	radiocollection := core.NewBaseCollection("radios")
	assert.Nil(t, app.Save(radiocollection))

	bands := []struct {
		frequency int
		channel   string
		band      string
		uciband   string
	}{
		{2412, "1", "2.4", "2g"},
		{5180, "36", "5", "5g"},
		{5955, "1", "6", "6g"},
		{58320, "1", "60", "60g"},
	}

	for _, b := range bands {
		record := core.NewRecord(radiocollection)
		record.Set("device", "something")
		record.Set("radio", "0")
		record.Set("frequency", b.frequency)

		// A specific frequency emits the band matching that frequency.
		assert.Equal(t, fmt.Sprintf(`
config wifi-device 'radio0'
        option channel '%s'
        option band '%s'
`, b.channel, b.uciband), generateRadioConfig(app, record, ""))

		// auto_frequency uses channel 'auto' and, with no band selected,
		// omits the band option.
		record.Set("auto_frequency", true)
		assert.Equal(t, `
config wifi-device 'radio0'
        option channel 'auto'
`, generateRadioConfig(app, record, ""))

		// A band selected alongside auto_frequency pins the band while the
		// channel stays 'auto'.
		record.Set("band", b.band)
		psc := ""
		if b.band == "6" {
			psc = "        list hostapd_options 'acs_exclude_6ghz_non_psc=1'\n"
		}
		assert.Equal(t, fmt.Sprintf(`
config wifi-device 'radio0'
        option channel 'auto'
%s        option band '%s'
`, psc, b.uciband), generateRadioConfig(app, record, ""))

		// An unknown band is ignored rather than emitted verbatim.
		record.Set("band", "7")
		assert.Equal(t, `
config wifi-device 'radio0'
        option channel 'auto'
`, generateRadioConfig(app, record, ""))
	}
}

// TestGenerateRadioConfigPSCOnlyACS covers restricting 6 GHz auto channel
// selection to the Preferred Scanning Channels.
func TestGenerateRadioConfigPSCOnlyACS(t *testing.T) {
	setup := func(t *testing.T, frequencies []int, band string, autoFrequency bool) (core.App, *core.Record) {
		app, err := tests.NewTestApp()
		assert.Nil(t, err)
		t.Cleanup(app.Cleanup)

		vlancollection := setupVlanCollection(t, app)
		wificollection := setupWifiCollection(t, app, vlancollection)
		devicecollection := setupDeviceCollection(t, app, wificollection)
		radiocollection := setupRadioCollection(t, app, devicecollection)
		freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)

		device := core.NewRecord(devicecollection)
		device.Set("health_status", "healthy")
		assert.Nil(t, app.Save(device))

		for _, freq := range frequencies {
			f := core.NewRecord(freqcollection)
			f.Set("device", device.Id)
			f.Set("radio", 2)
			f.Set("channel", 1)
			f.Set("frequency", freq)
			assert.Nil(t, app.Save(f))
		}

		radio := core.NewRecord(radiocollection)
		radio.Set("device", device.Id)
		radio.Set("radio", 2)
		radio.Set("band", band)
		radio.Set("auto_frequency", autoFrequency)
		radio.Set("enabled", true)
		radio.Set("tx_power_mode", "auto")
		assert.Nil(t, app.Save(radio))

		return app, radio
	}

	t.Run("6GHz auto excludes non-PSC channels", func(t *testing.T) {
		app, radio := setup(t, []int{5955, 6255, 5975, 6135}, "6", true)
		assert.Equal(t, `
config wifi-device 'radio2'
        option channel 'auto'
        list hostapd_options 'acs_exclude_6ghz_non_psc=1'
        option band '6g'
`, generateRadioConfig(app, radio, ""))
	})

	t.Run("5GHz auto is unaffected", func(t *testing.T) {
		// PSC is 6 GHz-only.
		app, radio := setup(t, []int{5180}, "5", true)
		assert.Equal(t, `
config wifi-device 'radio2'
        option channel 'auto'
        option band '5g'
`, generateRadioConfig(app, radio, ""))
	})

	t.Run("explicit frequency is unaffected", func(t *testing.T) {
		app, radio := setup(t, []int{5955, 6255, 5975}, "6", false)
		radio.Set("frequency", 6255)
		assert.Nil(t, app.Save(radio))
		assert.Equal(t, `
config wifi-device 'radio2'
        option channel '61'
        option band '6g'
`, generateRadioConfig(app, radio, ""))
	})

	t.Run("6GHz auto without a reported freqlist still excludes non-PSC", func(t *testing.T) {
		app, radio := setup(t, nil, "6", true)
		assert.Equal(t, `
config wifi-device 'radio2'
        option channel 'auto'
        list hostapd_options 'acs_exclude_6ghz_non_psc=1'
        option band '6g'
`, generateRadioConfig(app, radio, ""))
	})
}

// TestGenerateRadioConfigDerivedBandAndHtMode covers a radio nobody pinned
// anything on, so band and htmode come from what the device advertised. This
// is the ASUS BT8's radio2 (issue #59): discovered with no interface up, so it
// landed in the DB without a frequency and got neither band nor htmode.
func TestGenerateRadioConfigDerivedBandAndHtMode(t *testing.T) {
	// The BT8 reports the same modes on every radio; the band decides which
	// are usable and the width cap decides which one wins.
	bt8Modes := []string{
		"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160",
		"HE20", "HE40", "HE80", "HE160",
		"EHT20", "EHT40", "EHT80", "EHT160", "EHT320",
	}

	cases := []struct {
		name        string
		frequencies []int
		modes       []string
		expected    string
	}{
		{
			// EHT320 is advertised and unblocked, but 80 MHz still wins.
			name:        "6GHz",
			frequencies: []int{5955, 5975, 5995},
			modes:       bt8Modes,
			expected: `
config wifi-device 'radio2'
        option channel 'auto'
        option band '6g'
        option htmode 'EHT80'
`,
		},
		{
			name:        "5GHz",
			frequencies: []int{5180, 5200, 5220},
			modes:       bt8Modes,
			expected: `
config wifi-device 'radio2'
        option channel 'auto'
        option band '5g'
        option htmode 'EHT80'
`,
		},
		{
			// Caps at 20 MHz, as OpenWRT does for itself on this hardware.
			name:        "2.4GHz",
			frequencies: []int{2412, 2437, 2462},
			modes:       bt8Modes,
			expected: `
config wifi-device 'radio2'
        option channel 'auto'
        option band '2g'
        option htmode 'EHT20'
`,
		},
		{
			// A Wifi 5 radio gets VHT80, not EHT80.
			name:        "wifi5",
			frequencies: []int{5180, 5200},
			modes:       []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80"},
			expected: `
config wifi-device 'radio2'
        option channel 'auto'
        option band '5g'
        option htmode 'VHT80'
`,
		},
		{
			// Frequencies reported but no modes: htmode stays out rather
			// than being guessed from the band.
			name:        "no ht modes reported",
			frequencies: []int{5180, 5200},
			modes:       nil,
			expected: `
config wifi-device 'radio2'
        option channel 'auto'
        option band '5g'
`,
		},
		{
			// Band-switchable: picking one would be a guess, so neither
			// band nor htmode is emitted.
			name:        "multiple bands advertised",
			frequencies: []int{2412, 5180},
			modes:       bt8Modes,
			expected: `
config wifi-device 'radio2'
        option channel 'auto'
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, err := tests.NewTestApp()
			assert.Nil(t, err)
			defer app.Cleanup()

			vlancollection := setupVlanCollection(t, app)
			wificollection := setupWifiCollection(t, app, vlancollection)
			devicecollection := setupDeviceCollection(t, app, wificollection)
			radiocollection := setupRadioCollection(t, app, devicecollection)
			freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)
			htcollection := setupRadioHtModesCollection(t, app, devicecollection)

			device := core.NewRecord(devicecollection)
			device.Set("health_status", "healthy")
			assert.Nil(t, app.Save(device))

			for _, freq := range tc.frequencies {
				f := core.NewRecord(freqcollection)
				f.Set("device", device.Id)
				f.Set("radio", 2)
				f.Set("channel", 1)
				f.Set("frequency", freq)
				assert.Nil(t, app.Save(f))
			}
			if tc.modes != nil {
				h := core.NewRecord(htcollection)
				h.Set("device", device.Id)
				h.Set("radio", 2)
				h.Set("ht_modes", tc.modes)
				assert.Nil(t, app.Save(h))
			}

			// As updateRadios creates a radio discovered with no interface
			// up: no frequency, no band, no htmode.
			radio := core.NewRecord(radiocollection)
			radio.Set("device", device.Id)
			radio.Set("radio", 2)
			radio.Set("enabled", true)
			radio.Set("tx_power_mode", "auto")
			assert.Nil(t, app.Save(radio))

			assert.Equal(t, tc.expected, generateRadioConfig(app, radio, ""))
		})
	}
}

// TestGenerateRadioConfigExplicitBeatsDerived checks the user's pick always
// wins over what the device advertised.
func TestGenerateRadioConfigExplicitBeatsDerived(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)
	freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)
	htcollection := setupRadioHtModesCollection(t, app, devicecollection)

	device := core.NewRecord(devicecollection)
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	for _, freq := range []int{5180, 5200} {
		f := core.NewRecord(freqcollection)
		f.Set("device", device.Id)
		f.Set("radio", 1)
		f.Set("channel", 36)
		f.Set("frequency", freq)
		assert.Nil(t, app.Save(f))
	}
	h := core.NewRecord(htcollection)
	h.Set("device", device.Id)
	h.Set("radio", 1)
	h.Set("ht_modes", []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80", "EHT20", "EHT40", "EHT80"})
	assert.Nil(t, app.Save(h))

	radio := core.NewRecord(radiocollection)
	radio.Set("device", device.Id)
	radio.Set("radio", 1)
	radio.Set("tx_power_mode", "auto")
	radio.Set("htmode", "HT20")
	assert.Nil(t, app.Save(radio))

	// An explicit htmode is verbatim; the band still comes from the freqlist.
	assert.Equal(t, `
config wifi-device 'radio1'
        option channel 'auto'
        option band '5g'
        option htmode 'HT20'
`, generateRadioConfig(app, radio, ""))

	// A pinned frequency outranks the advertised band.
	radio.Set("frequency", 5180)
	radio.Set("htmode", "")
	assert.Nil(t, app.Save(radio))
	assert.Equal(t, `
config wifi-device 'radio1'
        option channel '36'
        option band '5g'
        option htmode 'EHT80'
`, generateRadioConfig(app, radio, ""))
}

// TestHandleOpenSohoMonitoringAbsentTxPowerList checks an omitted
// "txpowerlist" leaves the stored table alone while an empty one clears it.
// The dump omits it for a radio only a shared phy could answer for (issue
// #59); reading that as "no power levels" would wipe a working table.
func TestHandleOpenSohoMonitoringAbsentTxPowerList(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupRadioFrequenciesCollection(t, app, devicecollection)
	setupRadioTxPowersCollection(t, app, devicecollection)
	setupRadioHtModesCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	var radio0 OpenSohoRadio
	radio0.Name = "radio0"
	radio0.TxPowerList = &IwinfoTxPowerList{Results: []IwinfoTxPower{
		{Dbm: 20, Mw: 100},
		{Dbm: 23, Mw: 199},
	}}
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio0}}, false)

	recs, err := app.FindAllRecords("radio_tx_powers", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(recs))

	// No txpowerlist at all: the stored table survives untouched.
	radio0.TxPowerList = nil
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio0}}, false)

	recs, err = app.FindAllRecords("radio_tx_powers", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 2, len(recs))

	// An explicitly empty txpowerlist still means "no levels" and clears it.
	radio0.TxPowerList = &IwinfoTxPowerList{}
	handleOpenSohoMonitoring(app, d, OpenSohoData{Type: "OpenSoho", Radios: []OpenSohoRadio{radio0}}, false)

	recs, err = app.FindAllRecords("radio_tx_powers", dbx.HashExp{"device": d.Id, "radio": 0})
	assert.Nil(t, err)
	assert.Equal(t, 0, len(recs))
}

// TestUpdateRadiosAdoptsReportedBand covers a band-switchable radio: its
// freqlist spans 2.4 and 5 GHz, so the advertised frequencies can't say which
// band it is on and only the device's own UCI "band" can. Seen on
// openwrt-garage's radio2.
func TestUpdateRadiosAdoptsReportedBand(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupRadioCollection(t, app, devicecollection)
	freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)
	htcollection := setupRadioHtModesCollection(t, app, devicecollection)

	device := core.NewRecord(devicecollection)
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	for _, freq := range []int{2412, 2437, 5180, 5200, 5745} {
		f := core.NewRecord(freqcollection)
		f.Set("device", device.Id)
		f.Set("radio", 0)
		f.Set("channel", 1)
		f.Set("frequency", freq)
		assert.Nil(t, app.Save(f))
	}
	h := core.NewRecord(htcollection)
	h.Set("device", device.Id)
	h.Set("radio", 0)
	h.Set("ht_modes", []string{"HT20", "HT40", "VHT20", "VHT40", "VHT80"})
	assert.Nil(t, app.Save(h))

	// Discovered while idle, so no frequency - only the reported band says
	// which half of the freqlist applies.
	updateRadios(device, app, map[int]Radio{0: {Band: "5"}}, true, true)

	radios, err := getRadiosForDevice(device, app)
	assert.Nil(t, err)
	if !assert.Equal(t, 1, len(radios)) {
		return
	}
	assert.Equal(t, "5", radios[0].GetString("band"))
	assert.Equal(t, `
config wifi-device 'radio0'
        option channel 'auto'
        option band '5g'
        option htmode 'VHT80'
`, generateRadioConfig(app, radios[0], ""))

	// A band the user picked is never overwritten by what the device reports.
	radios[0].Set("band", "2.4")
	assert.Nil(t, app.Save(radios[0]))
	updateRadios(device, app, map[int]Radio{0: {Band: "5"}}, true, true)
	radios, err = getRadiosForDevice(device, app)
	assert.Nil(t, err)
	assert.Equal(t, "2.4", radios[0].GetString("band"))

	// An empty one is filled in, so a radio stored before the band was
	// carried over heals on the next report rather than staying bandless.
	radios[0].Set("band", "")
	assert.Nil(t, app.Save(radios[0]))
	updateRadios(device, app, map[int]Radio{0: {Band: "5"}}, true, true)
	radios, err = getRadiosForDevice(device, app)
	assert.Nil(t, err)
	assert.Equal(t, "5", radios[0].GetString("band"))

	// 60 GHz isn't one of the schema's values; skip it rather than fail the
	// save and lose the radio entirely.
	radios[0].Set("band", "")
	assert.Nil(t, app.Save(radios[0]))
	updateRadios(device, app, map[int]Radio{0: {Band: "60"}}, true, true)
	radios, err = getRadiosForDevice(device, app)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(radios))
	assert.Equal(t, "", radios[0].GetString("band"))
}

func TestGenerateRadioConfigTxPowerMilliWatt(t *testing.T) {
	app, _ := tests.NewTestApp()

	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	txcollection := setupRadioTxPowersCollection(t, app, devicecollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	// Two advertised power levels map to the same mW value; the highest dBm wins.
	for _, p := range []struct{ dbm, mw int }{{22, 158}, {23, 158}, {20, 100}} {
		rec := core.NewRecord(txcollection)
		rec.Set("device", d.Id)
		rec.Set("radio", 0)
		rec.Set("dbm", p.dbm)
		rec.Set("mw", p.mw)
		assert.Nil(t, app.Save(rec))
	}

	record := core.NewRecord(radiocollection)
	record.Set("device", d.Id)
	record.Set("radio", 0)
	record.Set("frequency", 2412)
	record.Set("tx_power_mode", "mW")
	record.Set("tx_power", 158)
	assert.Equal(t, generateRadioConfig(app, record, ""), `
config wifi-device 'radio0'
        option channel '1'
        option band '2g'
        option txpower '23'
`)

	// A mW value the device never advertised omits the txpower option
	// (saving such a record is rejected separately by validateRadioTxPower).
	record.Set("tx_power", 200)
	assert.Equal(t, generateRadioConfig(app, record, ""), `
config wifi-device 'radio0'
        option channel '1'
        option band '2g'
`)
}

// seedTxPowers creates radio_tx_powers rows for device+radio 0 from (dbm, mw)
// pairs and returns the device id. Radio 1 is intentionally left empty.
func seedTxPowers(t *testing.T, app core.App, levels [][2]int) string {
	devicecollection := core.NewBaseCollection("devices")
	assert.Nil(t, app.Save(devicecollection))
	txcollection := setupRadioTxPowersCollection(t, app, devicecollection)

	d := core.NewRecord(devicecollection)
	assert.Nil(t, app.Save(d))

	for _, l := range levels {
		rec := core.NewRecord(txcollection)
		rec.Set("device", d.Id)
		rec.Set("radio", 0)
		rec.Set("dbm", l[0])
		rec.Set("mw", l[1])
		assert.Nil(t, app.Save(rec))
	}
	return d.Id
}

func TestNearestTxPower(t *testing.T) {
	app, _ := tests.NewTestApp()
	device := seedTxPowers(t, app, [][2]int{{23, 199}, {20, 100}})

	// Exact mW match.
	exact, closest, err := nearestTxPower(app, device, 0, "mw", 199)
	assert.Nil(t, err)
	assert.True(t, exact)
	assert.Equal(t, 23, closest.GetInt("dbm"))

	// Exact dBm match.
	exact, _, err = nearestTxPower(app, device, 0, "dbm", 20)
	assert.Nil(t, err)
	assert.True(t, exact)

	// mW miss reports the nearest level (200 -> 199 mW / 23 dBm); value unchanged.
	exact, closest, err = nearestTxPower(app, device, 0, "mw", 200)
	assert.Nil(t, err)
	assert.False(t, exact)
	assert.Equal(t, 199, closest.GetInt("mw"))
	assert.Equal(t, 23, closest.GetInt("dbm"))

	// dBm miss reports the nearest level (22 -> 23 dBm); value unchanged.
	exact, closest, err = nearestTxPower(app, device, 0, "dbm", 22)
	assert.Nil(t, err)
	assert.False(t, exact)
	assert.Equal(t, 23, closest.GetInt("dbm"))

	// Nearest selection on both sides of the 100/199 midpoint (149.5).
	_, closest, err = nearestTxPower(app, device, 0, "mw", 149) // 49 vs 50 -> 100
	assert.Nil(t, err)
	assert.Equal(t, 100, closest.GetInt("mw"))
	_, closest, err = nearestTxPower(app, device, 0, "mw", 150) // 50 vs 49 -> 199
	assert.Nil(t, err)
	assert.Equal(t, 199, closest.GetInt("mw"))

	// A radio with no advertised levels: no exact, no closest, no error.
	exact, closest, err = nearestTxPower(app, device, 1, "mw", 199)
	assert.Nil(t, err)
	assert.False(t, exact)
	assert.Nil(t, closest)
}

func TestValidateRadioTxPower(t *testing.T) {
	app, _ := tests.NewTestApp()
	device := seedTxPowers(t, app, [][2]int{{23, 199}, {20, 100}})

	// auto/empty modes never consult the table.
	assert.Nil(t, validateRadioTxPower(app, device, 0, "auto", 12345))
	assert.Nil(t, validateRadioTxPower(app, device, 0, "", 12345))

	// Exact matches pass in both modes.
	assert.Nil(t, validateRadioTxPower(app, device, 0, "mW", 199))
	assert.Nil(t, validateRadioTxPower(app, device, 0, "dBm", 23))

	// mW miss hints the nearest supported level.
	err := validateRadioTxPower(app, device, 0, "mW", 200)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "200 mW is not a supported tx power")
	assert.Contains(t, err.Error(), "closest supported value is 199 mW (23 dBm)")

	// dBm miss (22 is nearer 23 than 20) hints the same level.
	err = validateRadioTxPower(app, device, 0, "dBm", 22)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "22 dBm is not a supported tx power")
	assert.Contains(t, err.Error(), "closest supported value is 199 mW (23 dBm)")

	// A radio with no advertised levels reports that, in either mode.
	err = validateRadioTxPower(app, device, 1, "mW", 199)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "has not reported any supported power levels")
	err = validateRadioTxPower(app, device, 1, "dBm", 23)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "has not reported any supported power levels")
}
func TestGenerateRadioConfigs(t *testing.T) {
	radios := make(map[int]Radio)
	radios[0] = Radio{Frequency: 2412, Channel: 1, HTmode: "HT20", TxPower: 23}
	radios[1] = Radio{Frequency: 5200, Channel: 40, HTmode: "HT40", TxPower: 19}
	app, _ := tests.NewTestApp()

	// Create devices collection
	devicecollection := core.NewBaseCollection("devices")
	err := app.Save(devicecollection)
	assert.Equal(t, err, nil)
	settingscollection := setupSettingsCollection(t, app)

	// Create radios collection
	radiocollection := core.NewBaseCollection("radios")
	x := 0.0
	radiocollection.Fields.Add(&core.NumberField{
		Name:     "radio",
		Required: false,
		Min:      &x,
		OnlyInt:  true,
	})
	radiocollection.Fields.Add(&core.RelationField{
		Name:          "device",
		Required:      false,
		MaxSelect:     1,
		CascadeDelete: false,
		CollectionId:  devicecollection.Id,
	})
	radiocollection.Fields.Add(&core.NumberField{
		Name:     "channel",
		Required: false,
		Min:      &x,
		OnlyInt:  true,
	})
	radiocollection.Fields.Add(&core.NumberField{
		Name:     "frequency",
		Required: false,
		Min:      &x,
		OnlyInt:  true,
	})
	radiocollection.Fields.Add(&core.TextField{
		Name:     "band",
		Required: false,
	})
	err = app.Save(radiocollection)
	assert.Equal(t, err, nil)

	// Add a dummy device
	d := core.NewRecord(devicecollection)
	app.Save(d)

	updateRadios(d, app, radios, true, true)
	radiocount, err := app.CountRecords("radios")
	assert.Equal(t, err, nil)
	assert.Equal(t, int64(2), radiocount, "Both radios should have been added")

	assert.Equal(t, `
config wifi-device 'radio0'
        option channel '1'
        option band '2g'

config wifi-device 'radio1'
        option channel '40'
        option band '5g'
`, generateRadioConfigs(d, app))

	country := core.NewRecord(settingscollection)
	country.Set("name", "country")
	country.Set("value", "DE")
	app.Save(country)

	assert.Equal(t, `
config wifi-device 'radio0'
        option channel '1'
        option band '2g'
        option country 'DE'

config wifi-device 'radio1'
        option channel '40'
        option band '5g'
        option country 'DE'
`, generateRadioConfigs(d, app))

}

// setupConfigGenCollections seeds every collection generateDeviceConfig
// queries; a missing one silently cancels the db context and fails the
// config save without an error. Returns the devices collection.
func setupConfigGenCollections(t testing.TB, app core.App) *core.Collection {
	tt, ok := t.(*testing.T)
	if !ok {
		t.Fatal("setupConfigGenCollections requires a *testing.T")
	}
	vlancollection := setupVlanCollection(tt, app)
	wificollection := setupWifiCollection(tt, app, vlancollection)
	clientcollection := setupClientsCollection(tt, app)
	devicecollection := setupDeviceCollection(tt, app, wificollection)
	setupWifiApsCollection(tt, app, devicecollection, wificollection)
	setupClientSteeringCollection(tt, app, clientcollection, devicecollection, wificollection)
	setupRadioCollection(tt, app, devicecollection)
	setupSettingsCollection(tt, app)
	setupSshKeyCollection(tt, app)
	ledscollection := core.NewBaseCollection("leds")
	ledscollection.Fields.Add(&core.TextField{Name: "name"})
	assert.Nil(t, app.Save(ledscollection))
	return devicecollection
}

func setupSshKeyCollection(t *testing.T, app core.App) *core.Collection {
	sshkeycollection := core.NewBaseCollection("ssh_keys")
	sshkeycollection.Fields.Add(&core.TextField{
		Name:     "key",
		Required: true,
		Min:      10,
	})
	err := app.Save(sshkeycollection)
	assert.Equal(t, err, nil)
	return sshkeycollection
}

func setupRadioCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	radiocollection := core.NewBaseCollection("radios")
	x := 0.0
	radiocollection.Fields.Add(&core.NumberField{
		Name:     "radio",
		Required: false,
		Min:      &x,
		OnlyInt:  true,
	})
	radiocollection.Fields.Add(&core.RelationField{
		Name:          "device",
		Required:      false,
		MaxSelect:     1,
		CascadeDelete: false,
		CollectionId:  devicecollection.Id,
	})
	radiocollection.Fields.Add(&core.SelectField{
		Name:      "frequency",
		Required:  false,
		MaxSelect: 1,
		Values: []string{
			"2412", "2417", "2422", "2427", "2432", "2437", "2442", "2447",
			"2452", "2457", "2462", "2467", "2472", "2484", "5160",
			"5180", "5200", "5220", "5240", "5260", "5280", "5300", "5320",
			"5500", "5520", "5540", "5560", "5580", "5600", "5620", "5640",
			"5660", "5680", "5700", "5720", "5745", "5765", "5785", "5805",
			"5825", "5845", "5865", "5885", "5935",
			"5955", "5975", "5995", "6015", "6035", "6055", "6075", "6095",
			"6115", "6135", "6155", "6175", "6195", "6215", "6235", "6255",
			"6275", "6295", "6315", "6335", "6355", "6375", "6395", "6415",
			"6435", "6455", "6475", "6495", "6515", "6535", "6555", "6575",
			"6595", "6615", "6635", "6655", "6675", "6695", "6715", "6735",
			"6755", "6775", "6795", "6815", "6835", "6855", "6875", "6895",
			"6915", "6935", "6955", "6975", "6995", "7015", "7035", "7055",
			"7075", "7095", "7115", "58320", "60480", "62640", "64800", "66960",
		},
	})
	radiocollection.Fields.Add(&core.SelectField{
		Name:      "band",
		Required:  false,
		MaxSelect: 1,
		Values:    []string{"2.4", "5", "6"},
	})
	radiocollection.Fields.Add(&core.TextField{
		Name:     "htmode",
		Required: false,
	})
	radiocollection.Fields.Add(&core.BoolField{
		Name:     "auto_frequency",
		Required: false,
	})
	radiocollection.Fields.Add(&core.BoolField{
		Name:     "enabled",
		Required: false,
	})
	radiocollection.Fields.Add(&core.SelectField{
		Name:      "tx_power_mode",
		Required:  true,
		MaxSelect: 1,
		Values:    []string{"auto", "dBm", "mW"},
	})
	radiocollection.Fields.Add(&core.NumberField{
		Name:     "tx_power",
		Required: false,
	})
	err := app.Save(radiocollection)
	assert.Equal(t, err, nil)
	return radiocollection

}
func setupPoeCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("poe")
	col.Fields.Add(&core.RelationField{
		Name:         "device",
		Required:     false,
		MaxSelect:    1,
		CollectionId: devicecollection.Id,
	})
	col.Fields.Add(&core.TextField{
		Name:     "port",
		Required: true,
	})
	col.Fields.Add(&core.SelectField{
		Name:      "priority",
		Required:  true,
		MaxSelect: 1,
		Values:    []string{"low", "normal", "high", "critical"},
	})
	col.Fields.Add(&core.TextField{
		Name: "status",
	})
	col.Fields.Add(&core.NumberField{
		Name: "consumption",
	})
	col.Fields.Add(&core.AutodateField{
		Name:     "updated",
		OnUpdate: true,
	})
	err := app.Save(col)
	assert.Equal(t, nil, err)
	return col
}

func setupLldpCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("lldp")
	col.Fields.Add(&core.RelationField{
		Name:         "device",
		Required:     true,
		MaxSelect:    1,
		CollectionId: devicecollection.Id,
	})
	col.Fields.Add(&core.TextField{
		Name:     "port",
		Required: true,
	})
	col.Fields.Add(&core.TextField{
		Name: "neighbor_name",
	})
	col.Fields.Add(&core.TextField{
		Name:     "neighbor_mac_address",
		Required: true,
	})
	col.Fields.Add(&core.AutodateField{
		Name:     "updated",
		OnUpdate: true,
	})
	err := app.Save(col)
	assert.Equal(t, nil, err)
	return col
}

func setupRadioFrequenciesCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("radio_frequencies")
	x := 0.0
	col.Fields.Add(&core.RelationField{
		Name:         "device",
		Required:     false,
		MaxSelect:    1,
		CollectionId: devicecollection.Id,
	})
	col.Fields.Add(&core.NumberField{
		Name: "radio",
		Min:  &x,
	})
	col.Fields.Add(&core.NumberField{
		Name:     "channel",
		Required: true,
	})
	col.Fields.Add(&core.NumberField{
		Name:     "frequency",
		Required: true,
	})
	col.Fields.Add(&core.SelectField{
		Name:      "flags",
		MaxSelect: 10,
		Values: []string{
			"indoor_only", "no_ht40-", "no_ht40+", "no_80mhz", "no_160mhz",
			"no_320mhz", "no_10mhz", "no_20mhz", "no_he", "no_ir",
		},
	})
	err := app.Save(col)
	assert.Equal(t, nil, err)
	return col
}
func setupRadioHtModesCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("radio_ht_modes")
	x := 0.0
	col.Fields.Add(&core.RelationField{
		Name:         "device",
		Required:     true,
		MaxSelect:    1,
		CollectionId: devicecollection.Id,
	})
	col.Fields.Add(&core.NumberField{
		Name: "radio",
		Min:  &x,
	})
	col.Fields.Add(&core.SelectField{
		Name:      "ht_modes",
		MaxSelect: 15,
		Values: []string{
			"HT20", "HT40", "VHT20", "VHT40", "VHT80", "VHT160",
			"HE20", "HE40", "HE80", "HE160",
			"EHT20", "EHT40", "EHT80", "EHT160", "EHT320",
		},
	})
	err := app.Save(col)
	assert.Equal(t, nil, err)
	return col
}
func setupRadioTxPowersCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("radio_tx_powers")
	x := 0.0
	col.Fields.Add(&core.RelationField{
		Name:         "device",
		Required:     false,
		MaxSelect:    1,
		CollectionId: devicecollection.Id,
	})
	col.Fields.Add(&core.NumberField{
		Name: "radio",
		Min:  &x,
	})
	col.Fields.Add(&core.NumberField{
		Name: "dbm",
	})
	col.Fields.Add(&core.NumberField{
		Name: "mw",
	})
	err := app.Save(col)
	assert.Equal(t, nil, err)
	return col
}
func setupDeviceCollection(t *testing.T, app core.App, wificollection *core.Collection) *core.Collection {
	devicecollection := core.NewBaseCollection("devices")
	devicecollection.Fields.Add(&core.TextField{
		Name:     "name",
		Required: false,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "health_status",
		Required: true,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "ip_address",
		Required: false, // True in the real collection
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "mac_address",
		Required: false, // True in the real collection
	})
	devicecollection.Fields.Add(&core.SelectField{
		Name:      "apply",
		MaxSelect: 1,
		Required:  false,
		Values:    []string{"vlan"},
	})
	devicecollection.Fields.Add(&core.RelationField{
		Name:         "wifis",
		MaxSelect:    99,
		Required:     false,
		CollectionId: wificollection.Id,
	})
	devicecollection.Fields.Add(&core.FileField{
		Name:      "config",
		Required:  false,
		Protected: true,
		MimeTypes: []string{"application/gzip"},
		Hidden:    true,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "config_status",
		Required: false,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "error_reason",
		Required: false,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "key",
		Required: false,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "uuid",
		Required: false,
	})
	devicecollection.Fields.Add(&core.BoolField{
		Name:     "enabled",
		Required: false,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "os",
		Required: false,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "model",
		Required: false,
	})
	devicecollection.Fields.Add(&core.TextField{
		Name:     "system",
		Required: false,
	})
	x := 0.0
	devicecollection.Fields.Add(&core.NumberField{
		Name:    "numradios",
		Min:     &x,
		OnlyInt: true,
	})
	err := app.Save(devicecollection)
	assert.Equal(t, err, nil)
	return devicecollection
}

func setupBridgesCollection(t *testing.T, app core.App, devicecollection *core.Collection, wificollection *core.Collection, ethernetcollection *core.Collection) *core.Collection {
	bridgescollection := core.NewBaseCollection("bridges")
	bridgescollection.Fields.Add(&core.RelationField{
		Name:          "device",
		Required:      false,
		MaxSelect:     1,
		CascadeDelete: false,
		CollectionId:  devicecollection.Id,
	})
	bridgescollection.Fields.Add(&core.TextField{
		Name:     "name",
		Required: false,
	})
	bridgescollection.Fields.Add(&core.NumberField{
		Name:     "tx_bytes",
		Required: false,
	})
	bridgescollection.Fields.Add(&core.NumberField{
		Name:     "rx_bytes",
		Required: false,
	})
	bridgescollection.Fields.Add(&core.RelationField{
		Name:          "ethernet",
		Required:      false,
		MaxSelect:     99,
		CascadeDelete: false,
		CollectionId:  ethernetcollection.Id,
	})
	bridgescollection.Fields.Add(&core.RelationField{
		Name:          "wifi",
		Required:      false,
		MaxSelect:     99,
		CascadeDelete: false,
		CollectionId:  wificollection.Id,
	})
	err := app.Save(bridgescollection)
	assert.Equal(t, err, nil)
	return bridgescollection
}

func setupEthernetCollection(t *testing.T, app core.App, devicecollection *core.Collection, porttaggingCollection *core.Collection) *core.Collection {
	ethernetcollection := core.NewBaseCollection("ethernet")
	ethernetcollection.Fields.Add(&core.RelationField{
		Name:          "device",
		Required:      false,
		MaxSelect:     1,
		CascadeDelete: false,
		CollectionId:  devicecollection.Id,
	})
	ethernetcollection.Fields.Add(&core.TextField{
		Name:     "name",
		Required: false,
	})
	ethernetcollection.Fields.Add(&core.RelationField{
		Name:          "config",
		Required:      false,
		MaxSelect:     1,
		CascadeDelete: false,
		CollectionId:  porttaggingCollection.Id,
	})
	ethernetcollection.Fields.Add(&core.TextField{
		Name:     "speed",
		Required: false,
	})
	ethernetcollection.Fields.Add(&core.NumberField{
		Name:     "tx_bytes",
		Required: false,
	})
	ethernetcollection.Fields.Add(&core.NumberField{
		Name:     "rx_bytes",
		Required: false,
	})
	err := app.Save(ethernetcollection)
	assert.Equal(t, err, nil)
	return ethernetcollection
}

func setupWifiCollection(t *testing.T, app core.App, vlancollection *core.Collection) *core.Collection {
	wificollection := core.NewBaseCollection("wifi_ssids")
	wificollection.Fields.Add(&core.TextField{
		Name:     "ssid",
		Required: true,
	})
	wificollection.Fields.Add(&core.TextField{
		Name:     "key",
		Required: true,
	})
	wificollection.Fields.Add(&core.TextField{
		Name:     "encryption",
		Required: true,
	})
	wificollection.Fields.Add(&core.BoolField{
		Name:     "ieee80211r",
		Required: true,
	})
	wificollection.Fields.Add(&core.NumberField{
		Name:     "ieee80211r_reassoc_deadline",
		Required: false,
	})
	wificollection.Fields.Add(&core.BoolField{
		Name:     "ieee80211v_bss_transition",
		Required: false,
	})
	wificollection.Fields.Add(&core.TextField{
		Name:     "ieee80211v_time_advertisement",
		Required: false,
	})
	wificollection.Fields.Add(&core.BoolField{
		Name:     "ieee80211v_proxy_arp",
		Required: false,
	})
	wificollection.Fields.Add(&core.BoolField{
		Name:     "ieee80211k",
		Required: false,
	})
	wificollection.Fields.Add(&core.NumberField{
		Name:     "dtim_period",
		Required: false,
	})
	wificollection.Fields.Add(&core.RelationField{
		Name:         "network",
		MaxSelect:    1,
		Required:     false,
		CollectionId: vlancollection.Id,
	})
	wificollection.Fields.Add(&core.BoolField{
		Name:     "enabled",
		Required: false,
	})
	wificollection.Fields.Add(&core.BoolField{
		Name:     "ieee80211k",
		Required: false,
	})
	wificollection.Fields.Add(&core.BoolField{
		Name:     "usteer",
		Required: false,
	})
	wificollection.Fields.Add(&core.AutodateField{
		Name:     "created",
		OnCreate: true,
	})

	err := app.Save(wificollection)
	assert.Equal(t, err, nil)
	return wificollection

}

func setupClientsCollection(t *testing.T, app core.App) *core.Collection {
	clientcollection := core.NewBaseCollection("clients2") // TODO figure out why we have a clash here
	clientcollection.Fields.Add(&core.TextField{
		Name:     "mac_address",
		Required: true,
	})
	clientcollection.Fields.Add(&core.TextField{
		Name:     "connected_to_hostname",
		Required: false,
	})
	clientcollection.Fields.Add(&core.NumberField{
		Name:     "signal",
		Required: false,
	})
	clientcollection.Fields.Add(&core.TextField{
		Name:     "ssid",
		Required: false,
	})
	clientcollection.Fields.Add(&core.NumberField{
		Name:     "frequency",
		Required: false,
	})
	clientcollection.Fields.Add(&core.NumberField{
		Name:     "channel",
		Required: false,
	})
	clientcollection.Fields.Add(&core.TextField{
		Name:     "device",
		Required: false,
	})
	err := app.Save(clientcollection)
	assert.Equal(t, err, nil)
	return clientcollection

}

func setupInterfacesCollection(t *testing.T, app core.App) *core.Collection {
	ifacecollection := core.NewBaseCollection("interfaces")
	ifacecollection.Fields.Add(&core.TextField{
		Name:     "device",
		Required: true,
	})
	ifacecollection.Fields.Add(&core.TextField{
		Name:     "wifi",
		Required: false,
	})
	ifacecollection.Fields.Add(&core.SelectField{
		Name:      "band",
		MaxSelect: 1,
		Required:  true,
		Values:    []string{"2.4", "5", "6", "60"},
	})
	ifacecollection.Fields.Add(&core.TextField{
		Name:     "mac_address",
		Required: false,
	})
	ifacecollection.Fields.Add(&core.TextField{
		Name:     "interface",
		Required: true,
	})
	ifacecollection.Fields.Add(&core.AutodateField{
		Name:     "created",
		OnCreate: true,
	})
	ifacecollection.Fields.Add(&core.AutodateField{
		Name:     "updated",
		OnCreate: true,
		OnUpdate: true,
	})
	err := app.Save(ifacecollection)
	assert.Equal(t, err, nil)
	return ifacecollection
}

func setupDeviceResourcesCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("device_resources")
	col.Fields.Add(&core.RelationField{
		Name:          "device",
		MaxSelect:     1,
		Required:      true,
		CollectionId:  devicecollection.Id,
		CascadeDelete: true,
	})
	col.Fields.Add(&core.DateField{
		Name:     "time",
		Required: true,
	})
	for _, name := range []string{"load1", "load5", "load15"} {
		col.Fields.Add(&core.NumberField{Name: name})
	}
	for _, name := range []string{"cpus", "mem_total", "mem_available", "mem_free", "mem_cached", "mem_buffered", "swap_total", "swap_free", "uptime"} {
		col.Fields.Add(&core.NumberField{Name: name, OnlyInt: true})
	}
	col.AddIndex("idx_device_resources_device_time", false, "device, time", "")
	err := app.Save(col)
	assert.Nil(t, err)
	return col
}

func setupClientResourcesCollection(t *testing.T, app core.App, clientcollection *core.Collection, devicecollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("client_resources")
	col.Fields.Add(&core.RelationField{
		Name:          "client",
		MaxSelect:     1,
		Required:      true,
		CollectionId:  clientcollection.Id,
		CascadeDelete: true,
	})
	col.Fields.Add(&core.RelationField{
		Name:          "device",
		MaxSelect:     1,
		Required:      true,
		CollectionId:  devicecollection.Id,
		CascadeDelete: true,
	})
	col.Fields.Add(&core.TextField{Name: "ssid"})
	col.Fields.Add(&core.SelectField{Name: "band", MaxSelect: 1, Values: []string{"2.4", "5", "6", "60"}})
	col.Fields.Add(&core.NumberField{Name: "signal"})
	col.Fields.Add(&core.DateField{
		Name:     "time",
		Required: true,
	})
	col.Fields.Add(&core.NumberField{Name: "rx_bytes", OnlyInt: true})
	col.Fields.Add(&core.NumberField{Name: "tx_bytes", OnlyInt: true})
	err := app.Save(col)
	assert.Nil(t, err)
	return col
}

// enableHistory sets history_retention_days, which is 0 (no history) by default.
func enableHistory(t *testing.T, app core.App, days int) {
	settingscollection := setupSettingsCollection(t, app)
	setting := core.NewRecord(settingscollection)
	setting.Set("name", "history_retention_days")
	setting.Set("value", strconv.Itoa(days))
	assert.Nil(t, app.Save(setting))
}

func setupSettingsCollection(t *testing.T, app core.App) *core.Collection {
	settingscollection := core.NewBaseCollection("settings")
	settingscollection.Fields.Add(&core.TextField{
		Name:     "name",
		Required: true,
	})
	settingscollection.Fields.Add(&core.TextField{
		Name:     "value",
		Required: true,
	})
	err := app.Save(settingscollection)
	assert.Nil(t, err)
	return settingscollection
}

func setupClientPskCollection(t *testing.T, app core.App, clientcollection *core.Collection, vlancollection *core.Collection, wificollection *core.Collection) *core.Collection {
	pskcollection := core.NewBaseCollection("wifi_client_psk")
	pskcollection.Fields.Add(&core.TextField{
		Name:     "password",
		Required: true,
	})

	pskcollection.Fields.Add(&core.RelationField{
		Name:         "clients",
		MaxSelect:    99, // For now one maximum
		Required:     false,
		CollectionId: clientcollection.Id,
	})

	pskcollection.Fields.Add(&core.RelationField{
		Name:         "vlan",
		MaxSelect:    1,
		Required:     false,
		CollectionId: vlancollection.Id,
	})

	pskcollection.Fields.Add(&core.RelationField{
		Name:         "wifi",
		MaxSelect:    1,
		Required:     true,
		CollectionId: wificollection.Id,
	})
	err := app.Save(pskcollection)
	assert.Nil(t, err)
	return pskcollection
}

func setupVlanCollection(t *testing.T, app core.App) *core.Collection {
	vlancollection := core.NewBaseCollection("vlan")
	vlancollection.Fields.Add(&core.TextField{
		Name:     "name",
		Required: true,
	})
	x := 1.0
	y := 4096.0
	vlancollection.Fields.Add(&core.NumberField{
		Name:     "number",
		Required: false,
		Min:      &x,
		Max:      &y,
		OnlyInt:  true,
	})
	vlancollection.Fields.Add(&core.TextField{
		Name:     "gateway_ip_config",
		Pattern:  "^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\\.){3}(25[0-4]|2[0-4][0-9]|1[0-9]{2}|[1-9][0-9]?)/(3[0-2]|[12][0-9]|[0-9])$",
		Required: false,
	})
	vlancollection.Fields.Add(&core.AutodateField{
		Name:     "created",
		OnCreate: true,
	})
	err := app.Save(vlancollection)
	assert.Equal(t, err, nil)
	return vlancollection
}

func expandVlanCollection(t *testing.T, app core.App, vlancollection *core.Collection, devicecollection *core.Collection) {
	vlancollection.Fields.Add(&core.RelationField{
		Name:         "gateway",
		MaxSelect:    1,
		Required:     false,
		CollectionId: devicecollection.Id,
	})
	err := app.Save(vlancollection)
	assert.Equal(t, err, nil)
}

func setupDhcpLeaseCollection(t *testing.T, app core.App) *core.Collection {
	dhcpcollection := core.NewBaseCollection("dhcp_leases")
	dhcpcollection.Fields.Add(&core.TextField{
		Name:     "mac_address",
		Required: true,
	})
	dhcpcollection.Fields.Add(&core.TextField{
		Name:     "ip_address",
		Required: true,
	})
	dhcpcollection.Fields.Add(&core.TextField{
		Name:     "hostname",
		Required: false,
	})
	dhcpcollection.Fields.Add(&core.DateField{
		Name:     "expiry",
		Required: false,
	})
	err := app.Save(dhcpcollection)
	assert.Equal(t, err, nil)
	return dhcpcollection
}

func setupDhcpReservationCollection(t *testing.T, app core.App, devicecollection *core.Collection) *core.Collection {
	collection := core.NewBaseCollection("dhcp_reservations")
	collection.Fields.Add(&core.TextField{Name: "hostname", Required: true})
	collection.Fields.Add(&core.TextField{Name: "mac_address", Required: true})
	collection.Fields.Add(&core.TextField{Name: "ip_address"})
	collection.Fields.Add(&core.RelationField{
		Name:         "dhcp_server",
		MaxSelect:    999,
		Required:     false,
		CollectionId: devicecollection.Id,
	})
	err := app.Save(collection)
	assert.Nil(t, err)
	return collection
}

func setupClientSteeringCollection(t *testing.T, app core.App, clientcollection *core.Collection, devicecollection *core.Collection, wificollection *core.Collection) *core.Collection {
	cscollection := core.NewBaseCollection("client_steering")
	cscollection.Fields.Add(&core.RelationField{
		Name:         "client",
		MaxSelect:    1,
		Required:     true,
		CollectionId: clientcollection.Id,
	})
	cscollection.Fields.Add(&core.RelationField{
		Name:         "wifi",
		MaxSelect:    1,
		Required:     true,
		CollectionId: wificollection.Id,
	})
	cscollection.Fields.Add(&core.RelationField{
		Name:         "whitelist",
		MaxSelect:    99,
		Required:     true,
		CollectionId: devicecollection.Id,
	})
	cscollection.Fields.Add(&core.SelectField{
		Name:      "enable",
		MaxSelect: 1,
		Required:  true,
		Values:    []string{"Always", "If all healthy", "If any healthy"},
	})
	cscollection.Fields.Add(&core.SelectField{
		Name:      "method",
		MaxSelect: 1,
		Required:  true,
		Values:    []string{"mac blacklist", "bss request (ieee80211v)", "ssid"},
	})
	cscollection.Fields.Add(&core.AutodateField{
		Name:     "created",
		OnCreate: true,
	})
	err := app.Save(cscollection)
	assert.Equal(t, err, nil)
	return cscollection
}

func setupPortTaggingCollection(t *testing.T, app core.App, vlancollection *core.Collection) *core.Collection {
	ptcollection := core.NewBaseCollection("port_tagging")
	ptcollection.Fields.Add(&core.TextField{
		Name:     "name",
		Required: true,
	})
	ptcollection.Fields.Add(&core.RelationField{
		Name:         "untagged",
		MaxSelect:    1,
		Required:     false,
		CollectionId: vlancollection.Id,
	})
	ptcollection.Fields.Add(&core.BoolField{
		Name:     "trunk",
		Required: false,
	})
	ptcollection.Fields.Add(&core.RelationField{
		Name:         "tagged",
		MaxSelect:    99,
		Required:     false,
		CollectionId: vlancollection.Id,
	})
	err := app.Save(ptcollection)
	assert.Equal(t, err, nil)
	return ptcollection
}

func TestGetTimeAdvertisementValue(t *testing.T) {
	flag, tzdata := getTimeAdvertisementValues("")
	assert.Equal(t, 0, flag)
	assert.Equal(t, "", tzdata)
	flag, tzdata = getTimeAdvertisementValues("non-existing")
	assert.Equal(t, 2, flag)
	assert.Equal(t, "non-existing", tzdata, "non-existing tz data should be returned without modification")
	flag, tzdata = getTimeAdvertisementValues("Disabled")
	assert.Equal(t, 0, flag)
	assert.Equal(t, "", tzdata)
	flag, tzdata = getTimeAdvertisementValues("UTC")
	assert.Equal(t, 2, flag)
	assert.Equal(t, "", tzdata)
	flag, tzdata = getTimeAdvertisementValues("Europe/Brussels")
	assert.Equal(t, 2, flag)
	assert.Equal(t, "CET-1CEST,M3.5.0,M10.5.0/3", tzdata)
	flag, tzdata = getTimeAdvertisementValues("America/New York")
	assert.Equal(t, 2, flag)
	assert.Equal(t, "EST5EDT,M3.2.0,M11.1.0", tzdata)
}

// Test for both steered and static SSID configs
func TestGenerateWifiRecordList(t *testing.T) {
	app, err := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	clientsteeringcollection := setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

	// Add a vlan
	v := core.NewRecord(vlancollection)
	v.Set("name", "wan")
	err = app.Save(v)
	assert.Equal(t, nil, err)

	// Add a wifi record
	w1 := core.NewRecord(wificollection)
	w1.Id = "somethingabcdef"
	w1.Set("ssid", "the_ssid")
	w1.Set("key", "the_key")
	w1.Set("ieee80211k", false)
	w1.Set("ieee80211r", true)
	w1.Set("ieee80211r_reassoc_deadline", 5000)
	w1.Set("encryption", "the_encryption")
	err = app.Save(w1)
	assert.Equal(t, nil, err)

	// Add a dirty delay to ensure stable sorting
	time.Sleep(1 * time.Millisecond)

	// Ensure this wifi record is alphabetically before the w1
	w2 := core.NewRecord(wificollection)
	w2.Id = "bbbbthingabcdef"
	w2.Set("ssid", "bbb_the_ssid")
	w2.Set("key", "bbb_the_key")
	w2.Set("ieee80211k", false)
	w2.Set("ieee80211r", true)
	w2.Set("ieee80211r_reassoc_deadline", 5000)
	w2.Set("encryption", "the_encryption")
	err = app.Save(w2)
	assert.Equal(t, nil, err)

	// Add a dirty delay to ensure stable sorting
	time.Sleep(1 * time.Millisecond)

	// Ensure this wifi record is alphabetically before the w1 and w2
	w3 := core.NewRecord(wificollection)
	w3.Id = "aaaathingabcdef"
	w3.Set("ssid", "aaa_the_ssid")
	w3.Set("key", "aaa_the_key")
	w3.Set("ieee80211k", false)
	w3.Set("ieee80211r", true)
	w3.Set("ieee80211r_reassoc_deadline", 5000)
	w3.Set("encryption", "the_encryption")
	err = app.Save(w3)
	assert.Equal(t, nil, err)

	// Add a client
	c := core.NewRecord(clientcollection)
	c.Set("mac_address", "11:22:33:44:55:66")
	err = app.Save(c)
	assert.Equal(t, nil, err)

	// Add a device
	d1 := core.NewRecord(devicecollection)
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	err = app.Save(d1)
	assert.Equal(t, nil, err)

	// Add a device
	d2 := core.NewRecord(devicecollection)
	d2.Set("name", "the_device2")
	d2.Set("health_status", "healthy")
	err = app.Save(d2)
	assert.Equal(t, nil, err)

	// w2 is shared across both devices in a single wifi_aps record
	ap1 := core.NewRecord(wifiapscollection)
	ap1.Set("device", []string{d1.Id, d2.Id})
	ap1.Set("wifi", w2.Id)
	ap1.Set("band", []string{"2.4", "5"})
	err = app.Save(ap1)
	assert.Equal(t, nil, err)

	// w1 is only on d1
	ap2 := core.NewRecord(wifiapscollection)
	ap2.Set("device", []string{d1.Id})
	ap2.Set("wifi", w1.Id)
	ap2.Set("band", []string{"2.4", "5"})
	err = app.Save(ap2)
	assert.Equal(t, nil, err)

	wifilist1, err := generateWifiRecordList(app, d1)
	assert.Equal(t, nil, err)
	assert.Equal(t, 2, len(wifilist1))
	assert.Equal(t, "somethingabcdef", wifilist1[0].Id)
	assert.Equal(t, "bbbbthingabcdef", wifilist1[1].Id)

	wifilist2, err := generateWifiRecordList(app, d2)
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(wifilist2))
	assert.Equal(t, "bbbbthingabcdef", wifilist2[0].Id)

	// On device 2 add a steering config
	cs1 := core.NewRecord(clientsteeringcollection)
	cs1.Set("client", c.Id)
	cs1.Set("whitelist", d2.Id)
	cs1.Set("wifi", w1.Id)
	cs1.Set("enable", "Always")
	cs1.Set("method", "ssid")
	err = app.Save(cs1)
	assert.Equal(t, nil, err)

	// Add a dirty delay to ensure stable sorting
	time.Sleep(1 * time.Millisecond)

	// On device 2 add a steering config
	cs2 := core.NewRecord(clientsteeringcollection)
	cs2.Set("client", c.Id)
	cs2.Set("whitelist", d2.Id)
	cs2.Set("wifi", w3.Id)
	cs2.Set("enable", "Always")
	cs2.Set("method", "ssid")
	err = app.Save(cs2)
	assert.Equal(t, nil, err)

	wifilist1, err = generateWifiRecordList(app, d1)
	assert.Equal(t, nil, err)
	assert.Equal(t, 2, len(wifilist1))
	assert.Equal(t, "somethingabcdef", wifilist1[0].Id)
	assert.Equal(t, "bbbbthingabcdef", wifilist1[1].Id)

	wifilist2, err = generateWifiRecordList(app, d2)
	assert.Equal(t, nil, err)
	assert.Equal(t, 3, len(wifilist2))
	assert.Equal(t, "bbbbthingabcdef", wifilist2[0].Id)
	assert.Equal(t, "somethingabcdef", wifilist2[1].Id)
	assert.Equal(t, "aaaathingabcdef", wifilist2[2].Id)
}

// Test the different Wifi configs
func TestGenerateWifiConfig(t *testing.T) {
	app, err := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	clientsteeringcollection := setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)

	// Add a vlan
	v := core.NewRecord(vlancollection)
	v.Set("name", "wan")
	err = app.Save(v)
	assert.Equal(t, nil, err)

	// Add a wifi record
	w := core.NewRecord(wificollection)
	w.Id = "somethingabcdef"
	w.Set("ssid", "the_ssid")
	w.Set("key", "the_key")
	w.Set("hidden", false)
	w.Set("isolate_clients", false)
	w.Set("key", "the_key")
	w.Set("ieee80211k", false)
	w.Set("ieee80211r", true)
	w.Set("ieee80211r_reassoc_deadline", 5000)
	w.Set("encryption", "the_encryption")
	w.Set("enabled", true)
	err = app.Save(w)
	assert.Equal(t, nil, err)
	wr := WifiRecord{Record: w}

	// Add a client
	c := core.NewRecord(clientcollection)
	c.Set("mac_address", "11:22:33:44:55:66")
	err = app.Save(c)
	assert.Equal(t, nil, err)

	// Add a device
	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device1")
	d.Set("health_status", "healthy")
	err = app.Save(d)
	assert.Equal(t, nil, err)

	// Add a device
	d2 := core.NewRecord(devicecollection)
	d2.Set("name", "the_device2")
	d2.Set("health_status", "healthy")
	err = app.Save(d2)
	assert.Equal(t, nil, err)

	// Add the radio the config is generated for
	radio := core.NewRecord(radiocollection)
	radio.Set("device", d.Id)
	radio.Set("radio", 4)
	radio.Set("tx_power_mode", "auto")
	err = app.Save(radio)
	assert.Equal(t, nil, err)
	radioProxy := records.NewRadio(radio)

	// Generate a config
	wificonfig, has_psk := generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.False(t, has_psk)
	assert.Equal(t, wificonfig, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'lan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'the_encryption'
        option key 'the_key'
        option hidden '0'
        option isolate '0'
        option ieee80211k '0'
        option ieee80211r '1'
        option reassociation_deadline '5000'
        option time_advertisement '0'
        option time_zone ''
        option dtim_period '1'
        option ft_over_ds '0'
        option ft_psk_generate_local '0'
`)

	// Verify the client isolation and hidden BSSID
	w.Set("hidden", true)
	w.Set("isolate_clients", true)

	// Generate a config
	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.False(t, has_psk)
	assert.Equal(t, wificonfig, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'lan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'the_encryption'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '0'
        option ieee80211r '1'
        option reassociation_deadline '5000'
        option time_advertisement '0'
        option time_zone ''
        option dtim_period '1'
        option ft_over_ds '0'
        option ft_psk_generate_local '0'
`)

	// Generate a config with 80211k enabled
	w.Set("ieee80211k", true)
	// Generate a config with 80211r disabled
	w.Set("ieee80211r", false)
	w.Set("ieee80211r_reassoc_deadline", 0)
	// and with 80211v enabled
	w.Set("ieee80211v_bss_transition", true)
	err = app.Save(w)
	// Verify the encryption defaults to WPA2
	w.Set("encryption", "")

	// Generate a config
	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.False(t, has_psk)
	assert.Equal(t, wificonfig, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'lan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '0'
        option time_zone ''
        option bss_transition '1'
        option dtim_period '1'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
`)

	// Generate a config with network set to wan
	w.Set("network", v.Id)
	err = app.Save(w)

	// Generate a config
	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.False(t, has_psk)
	assert.Equal(t, wificonfig, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '0'
        option time_zone ''
        option bss_transition '1'
        option dtim_period '1'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
`)

	// Test the clientsteering, client should be steered away from this AP
	cs := core.NewRecord(clientsteeringcollection)
	cs.Set("client", c.Id)
	cs.Set("whitelist", []string{d2.Id})
	cs.Set("wifi", w.Id)
	cs.Set("enable", "Always")
	cs.Set("method", "mac blacklist")
	err = app.Save(cs)
	assert.Equal(t, nil, err)
	assert.Equal(t, []string{d2.Id}, cs.GetStringSlice("whitelist"))
	// Generate a config
	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.False(t, has_psk)
	assert.Equal(t, wificonfig, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '0'
        option time_zone ''
        option bss_transition '1'
        option dtim_period '1'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
        option macfilter 'deny'
        list maclist '11:22:33:44:55:66'
`)

	// More checks of different settings since we don't want to check too many at once
	w.Set("ieee80211v_wnm_sleep_mode", true)
	// Explicitely set the time advertisement to disabled
	w.Set("ieee80211v_time_advertisement", "Disabled")
	// Generate a config
	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.False(t, has_psk)
	assert.Equal(t, wificonfig, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '0'
        option time_zone ''
        option wnm_sleep_mode '1'
        option wnm_sleep_mode_no_keys '0'
        option bss_transition '1'
        option dtim_period '1'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
        option macfilter 'deny'
        list maclist '11:22:33:44:55:66'
`)

	// Test the timezone
	w.Set("ieee80211v_time_advertisement", "Europe/Brussels")
	// Test proxy ARP
	w.Set("ieee80211v_proxy_arp", true)
	// Change DTIM period
	w.Set("dtim_period", 3)

	// Generate a config
	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.False(t, has_psk)
	assert.Equal(t, wificonfig, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '2'
        option time_zone 'CET-1CEST,M3.5.0,M10.5.0/3'
        option wnm_sleep_mode '1'
        option wnm_sleep_mode_no_keys '0'
        option proxy_arp '1'
        option bss_transition '1'
        option dtim_period '3'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
        option macfilter 'deny'
        list maclist '11:22:33:44:55:66'
`)

	clientpskcollection := setupClientPskCollection(t, app, clientcollection, vlancollection, wificollection)
	// Simplest case: no client specified
	psk1 := core.NewRecord(clientpskcollection)
	psk1.Id = "somethingapsk03"
	psk1.Set("password", "aaaabbbb")
	psk1.Set("wifi", w.Id)
	err = app.Save(psk1)
	assert.Nil(t, err)

	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.True(t, has_psk)

	assert.Equal(t, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '2'
        option time_zone 'CET-1CEST,M3.5.0,M10.5.0/3'
        option wnm_sleep_mode '1'
        option wnm_sleep_mode_no_keys '0'
        option proxy_arp '1'
        option bss_transition '1'
        option dtim_period '3'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
        option macfilter 'deny'
        list maclist '11:22:33:44:55:66'

config wifi-station 'psk_somethingapsk03_wifi_3_radio4_0'
        option iface 'wifi_3_radio4'
        option key 'aaaabbbb'
        option mac '00:00:00:00:00:00'
`, wificonfig)

	// Verify that a disabled wifi record generates option disabled '1'
	w.Set("enabled", false)
	wificonfig, _ = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.Equal(t, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '1'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '2'
        option time_zone 'CET-1CEST,M3.5.0,M10.5.0/3'
        option wnm_sleep_mode '1'
        option wnm_sleep_mode_no_keys '0'
        option proxy_arp '1'
        option bss_transition '1'
        option dtim_period '3'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
        option macfilter 'deny'
        list maclist '11:22:33:44:55:66'

config wifi-station 'psk_somethingapsk03_wifi_3_radio4_0'
        option iface 'wifi_3_radio4'
        option key 'aaaabbbb'
        option mac '00:00:00:00:00:00'
`, wificonfig)

	// Re-enable and verify it generates option disabled '0'
	w.Set("enabled", true)
	wificonfig, _ = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.Equal(t, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the_ssid'
        option encryption 'psk2+ccmp'
        option key 'the_key'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '2'
        option time_zone 'CET-1CEST,M3.5.0,M10.5.0/3'
        option wnm_sleep_mode '1'
        option wnm_sleep_mode_no_keys '0'
        option proxy_arp '1'
        option bss_transition '1'
        option dtim_period '3'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
        option macfilter 'deny'
        list maclist '11:22:33:44:55:66'

config wifi-station 'psk_somethingapsk03_wifi_3_radio4_0'
        option iface 'wifi_3_radio4'
        option key 'aaaabbbb'
        option mac '00:00:00:00:00:00'
`, wificonfig)

	// Verify that an apostrophe in the ssid/key/psk password is escaped for UCI
	w.Set("ssid", "the{'ssid")
	w.Set("key", "abc{'U")

	psk1.Set("password", "psk{'pass")
	err = app.Save(psk1)
	assert.Nil(t, err)

	wificonfig, has_psk = generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
	assert.True(t, has_psk)
	assert.Equal(t, `
config wifi-iface 'wifi_3_radio4'
        option device 'radio4'
        option network 'wan'
        option disabled '0'
        option mode 'ap'
        option ssid 'the{'\''ssid'
        option encryption 'psk2+ccmp'
        option key 'abc{'\''U'
        option hidden '1'
        option isolate '1'
        option ieee80211k '1'
        option ieee80211r '0'
        option reassociation_deadline '1000'
        option time_advertisement '2'
        option time_zone 'CET-1CEST,M3.5.0,M10.5.0/3'
        option wnm_sleep_mode '1'
        option wnm_sleep_mode_no_keys '0'
        option proxy_arp '1'
        option bss_transition '1'
        option dtim_period '3'
        option ft_over_ds '0'
        option ft_psk_generate_local '1'
        option macfilter 'deny'
        list maclist '11:22:33:44:55:66'

config wifi-station 'psk_somethingapsk03_wifi_3_radio4_0'
        option iface 'wifi_3_radio4'
        option key 'psk{'\''pass'
        option mac '00:00:00:00:00:00'
`, wificonfig)
}

func TestGenerateWifiConfigEncryptionOn6GHz(t *testing.T) {
	app, err := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)

	// Add a device
	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device")
	d.Set("health_status", "healthy")
	err = app.Save(d)
	assert.Equal(t, nil, err)

	// Add a 6 GHz radio
	radio := core.NewRecord(radiocollection)
	radio.Set("device", d.Id)
	radio.Set("radio", 4)
	radio.Set("frequency", 6115)
	radio.Set("tx_power_mode", "auto")
	err = app.Save(radio)
	assert.Equal(t, nil, err)
	radioProxy := records.NewRadio(radio)
	assert.True(t, radioProxy.IsBand6GHz())

	// A 6 GHz radio discovered while idle has no frequency, only the band the
	// device reported - it must still get the SAE override.
	idle := core.NewRecord(radiocollection)
	idle.Set("device", d.Id)
	idle.Set("radio", 5)
	idle.Set("band", "6")
	idle.Set("auto_frequency", true)
	idle.Set("tx_power_mode", "auto")
	assert.Nil(t, app.Save(idle))
	assert.True(t, records.NewRadio(idle).IsBand6GHz())

	scenarios := []struct {
		encryption string
		expected   string
	}{
		{"psk2+ccmp", "sae"},
		{"psk-mixed", "sae"},
		{"sae-mixed", "sae"},
		{"sae", "sae"},
		{"none", "sae"},
		{"owe", "owe"},
	}

	for _, s := range scenarios {
		t.Run(s.encryption, func(t *testing.T) {
			w := core.NewRecord(wificollection)
			w.Set("ssid", "the_ssid")
			w.Set("key", "the_key")
			w.Set("encryption", s.encryption)
			w.Set("enabled", true)
			w.Set("ieee80211r", true)
			err = app.Save(w)
			assert.Equal(t, nil, err)
			wr := WifiRecord{Record: w}

			wificonfig, _ := generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)
			assert.Contains(t, wificonfig, fmt.Sprintf("option encryption '%s'\n", s.expected))
			assert.Contains(t, wificonfig, "option ft_psk_generate_local '0'\n")
		})
	}
}

// Client specific PSKs are WPA2 only, so they must not be emitted on a 6GHz
// radio, while the other radios of the same wifi still get them.
func TestGenerateWifiConfigClientPskSkipped6GHz(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)
	clientpskcollection := setupClientPskCollection(t, app, clientcollection, vlancollection, wificollection)

	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	w := core.NewRecord(wificollection)
	w.Set("ssid", "the_ssid")
	w.Set("key", "the_key")
	w.Set("encryption", "psk2+ccmp")
	w.Set("enabled", true)
	w.Set("ieee80211r", true)
	assert.Nil(t, app.Save(w))
	wr := WifiRecord{Record: w}

	psk := core.NewRecord(clientpskcollection)
	psk.Id = "somethingapsk01"
	psk.Set("password", "aaaabbbb")
	psk.Set("wifi", w.Id)
	assert.Nil(t, app.Save(psk))

	radio24 := core.NewRecord(radiocollection)
	radio24.Set("device", d.Id)
	radio24.Set("radio", 0)
	radio24.Set("frequency", 2412)
	radio24.Set("tx_power_mode", "auto")
	assert.Nil(t, app.Save(radio24))

	radio6 := core.NewRecord(radiocollection)
	radio6.Set("device", d.Id)
	radio6.Set("radio", 2)
	radio6.Set("frequency", 6115)
	radio6.Set("tx_power_mode", "auto")
	assert.Nil(t, app.Save(radio6))

	wificonfig, has_psk := generateWifiConfig(wr, 1, 0, app, d, records.NewRadio(radio24), true)
	assert.True(t, has_psk)
	assert.Contains(t, wificonfig, "config wifi-station 'psk_somethingapsk01_wifi_1_radio0_0'\n")

	wificonfig, has_psk = generateWifiConfig(wr, 1, 2, app, d, records.NewRadio(radio6), true)
	assert.False(t, has_psk)
	assert.NotContains(t, wificonfig, "wifi-station")
}

// TestGenerateWifiConfigDynamicVlan verifies dynamic_vlan is only set when a
// client PSK assigns a VLAN, so hostapd leaves the VLAN bridging to netifd.
func TestGenerateWifiConfigDynamicVlan(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)
	clientpskcollection := setupClientPskCollection(t, app, clientcollection, vlancollection, wificollection)

	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device")
	d.Set("health_status", "healthy")
	assert.Nil(t, app.Save(d))

	w := core.NewRecord(wificollection)
	w.Set("ssid", "the_ssid")
	w.Set("key", "the_key")
	w.Set("encryption", "psk2+ccmp")
	w.Set("enabled", true)
	w.Set("ieee80211r", true)
	assert.Nil(t, app.Save(w))
	wr := WifiRecord{Record: w}

	radio24 := core.NewRecord(radiocollection)
	radio24.Set("device", d.Id)
	radio24.Set("radio", 0)
	radio24.Set("frequency", 2412)
	radio24.Set("tx_power_mode", "auto")
	assert.Nil(t, app.Save(radio24))

	// No client PSKs
	wificonfig, _ := generateWifiConfig(wr, 1, 0, app, d, records.NewRadio(radio24), false)
	assert.NotContains(t, wificonfig, "dynamic_vlan")

	// A client PSK without a VLAN
	psk := core.NewRecord(clientpskcollection)
	psk.Id = "somethingapsk01"
	psk.Set("password", "aaaabbbb")
	psk.Set("wifi", w.Id)
	assert.Nil(t, app.Save(psk))

	wificonfig, has_psk := generateWifiConfig(wr, 1, 0, app, d, records.NewRadio(radio24), false)
	assert.True(t, has_psk)
	assert.NotContains(t, wificonfig, "dynamic_vlan")

	// A client PSK with a VLAN
	printer_vlan := core.NewRecord(vlancollection)
	printer_vlan.Set("name", "printer")
	printer_vlan.Set("number", "140")
	assert.Nil(t, app.Save(printer_vlan))

	psk.Set("vlan", printer_vlan.Id)
	assert.Nil(t, app.Save(psk))

	wificonfig, has_psk = generateWifiConfig(wr, 1, 0, app, d, records.NewRadio(radio24), false)
	assert.True(t, has_psk)
	assert.Contains(t, wificonfig, "        option ft_psk_generate_local '1'\n        option dynamic_vlan '1'\n")
	assert.Equal(t, 1, strings.Count(wificonfig, "dynamic_vlan"))
}

// TestGenerateWifiConfig80211vOptions verifies that wnm_sleep_mode,
// proxy_arp and bss_transition are each only written to the generated
// UCI config when their corresponding field is enabled - independently
// of one another and of usteer - since wpad-basic rejects them outright.
func TestGenerateWifiConfig80211vOptions(t *testing.T) {
	app, err := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)

	// Add a device
	d := core.NewRecord(devicecollection)
	d.Set("name", "the_device")
	d.Set("health_status", "healthy")
	err = app.Save(d)
	assert.Equal(t, nil, err)

	// Add a radio
	radio := core.NewRecord(radiocollection)
	radio.Set("device", d.Id)
	radio.Set("radio", 4)
	radio.Set("tx_power_mode", "auto")
	err = app.Save(radio)
	assert.Equal(t, nil, err)
	radioProxy := records.NewRadio(radio)

	scenarios := []struct {
		name           string
		wnmSleepMode   bool
		proxyArp       bool
		bssTransition  bool
		wantWnmSleep   bool
		wantProxyArp   bool
		wantBssTransit bool
	}{
		{"all disabled", false, false, false, false, false, false},
		{"wnm_sleep_mode only", true, false, false, true, false, false},
		{"proxy_arp only", false, true, false, false, true, false},
		{"bss_transition only", false, false, true, false, false, true},
		{"all enabled", true, true, true, true, true, true},
	}

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			w := core.NewRecord(wificollection)
			w.Set("ssid", "the_ssid")
			w.Set("key", "the_key")
			w.Set("encryption", "psk2+ccmp")
			w.Set("enabled", true)
			w.Set("ieee80211r", true)
			w.Set("ieee80211v_wnm_sleep_mode", s.wnmSleepMode)
			w.Set("ieee80211v_proxy_arp", s.proxyArp)
			w.Set("ieee80211v_bss_transition", s.bssTransition)
			err = app.Save(w)
			assert.Equal(t, nil, err)
			wr := WifiRecord{Record: w}

			wificonfig, _ := generateWifiConfig(wr, 3, 4, app, d, radioProxy, false)

			if s.wantWnmSleep {
				assert.Contains(t, wificonfig, "        option wnm_sleep_mode '1'\n")
				assert.Contains(t, wificonfig, "        option wnm_sleep_mode_no_keys '0'\n")
			} else {
				assert.NotContains(t, wificonfig, "wnm_sleep_mode")
			}

			if s.wantProxyArp {
				assert.Contains(t, wificonfig, "        option proxy_arp '1'\n")
			} else {
				assert.NotContains(t, wificonfig, "proxy_arp")
			}

			if s.wantBssTransit {
				assert.Contains(t, wificonfig, "        option bss_transition '1'\n")
			} else {
				assert.NotContains(t, wificonfig, "bss_transition")
			}
		})
	}
}

func TestIsUnHealthyQuorumReached(t *testing.T) {
	allofflineset := make(map[string]struct{})
	allofflineset["device1"] = struct{}{}
	allofflineset["device2"] = struct{}{}
	allofflineset["device3"] = struct{}{}

	{
		whitelist := []string{}
		assert.False(t, isUnHealthyQuorumReached(allofflineset, whitelist, true))
		assert.False(t, isUnHealthyQuorumReached(allofflineset, whitelist, false))
	}

	{ // List contains one device, which is offline
		whitelist := []string{"device1"}
		assert.True(t, isUnHealthyQuorumReached(allofflineset, whitelist, true))
		assert.True(t, isUnHealthyQuorumReached(allofflineset, whitelist, false))
	}
	{ // List contains two devices, which are offline
		whitelist := []string{"device1", "device2"}
		assert.True(t, isUnHealthyQuorumReached(allofflineset, whitelist, true))
		assert.True(t, isUnHealthyQuorumReached(allofflineset, whitelist, false))
	}
	{ // List contains two devices, one is offline
		whitelist := []string{"device1", "device4"}
		assert.True(t, isUnHealthyQuorumReached(allofflineset, whitelist, true))
		assert.False(t, isUnHealthyQuorumReached(allofflineset, whitelist, false)) // Not all offline
	}
	{ // List contains two devices, none are offline
		whitelist := []string{"device4", "device5"}
		assert.False(t, isUnHealthyQuorumReached(allofflineset, whitelist, true))
		assert.False(t, isUnHealthyQuorumReached(allofflineset, whitelist, false))
	}
}

func TestCIDRToMask(t *testing.T) {
	// Test the classics
	mask, err := CIDRToMask(32)
	assert.Equal(t, nil, err)
	assert.Equal(t, "255.255.255.255", mask)
	mask, err = CIDRToMask(24)
	assert.Equal(t, nil, err)
	assert.Equal(t, "255.255.255.0", mask)
	mask, err = CIDRToMask(16)
	assert.Equal(t, nil, err)
	assert.Equal(t, "255.255.0.0", mask)
	mask, err = CIDRToMask(8)
	assert.Equal(t, nil, err)
	assert.Equal(t, "255.0.0.0", mask)
	mask, err = CIDRToMask(0)
	assert.Equal(t, nil, err)
	assert.Equal(t, "0.0.0.0", mask)
	// Test a funky one too
	mask, err = CIDRToMask(17)
	assert.Equal(t, nil, err)
	assert.Equal(t, "255.255.128.0", mask)
	// Test the outliers
	mask, err = CIDRToMask(33)
	assert.Equal(t, nil, err)
	assert.Equal(t, "255.255.255.255", mask)
	// Test the outliers
	mask, err = CIDRToMask(-1)
	assert.Equal(t, nil, err)
	assert.Equal(t, "0.0.0.0", mask)
}

func TestDhcpClientUpdate(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Equal(t, nil, err)
	defer app.Cleanup()
	leaseslist := []DHCPLease{
		{
			MACAddress: "00:1A:2B:3C:4D:5E",
			ClientID:   "01:00:1A:2B:3C:4D:5E",
			IPAddress:  "192.168.1.10",
			Hostname:   "device1",
			Expiry:     1234,
		},
		{
			MACAddress: "00:1A:2B:3C:4D:5F",
			ClientID:   "01:00:1A:2B:3C:4D:5F",
			IPAddress:  "192.168.1.11",
			Hostname:   "device2",
			Expiry:     5678,
		},
	}
	expiryTime := types.DateTime{}
	setupDhcpLeaseCollection(t, app)
	storeDHCPLeases(app, leaseslist, expiryTime)
	records, err := app.FindAllRecords("dhcp_leases")
	assert.Equal(t, nil, err)
	assert.Equal(t, 2, len(records))

	assert.Equal(t, "00:1A:2B:3C:4D:5E", records[0].GetString("mac_address"))
	assert.Equal(t, "192.168.1.10", records[0].GetString("ip_address"))
	assert.Equal(t, "device1", records[0].GetString("hostname"))
	assert.Equal(t, "1970-01-01 00:20:34.000Z", records[0].GetString("expiry"))

	assert.Equal(t, "00:1A:2B:3C:4D:5F", records[1].GetString("mac_address"))
	assert.Equal(t, "192.168.1.11", records[1].GetString("ip_address"))
	assert.Equal(t, "device2", records[1].GetString("hostname"))
	assert.Equal(t, "1970-01-01 01:34:38.000Z", records[1].GetString("expiry"))

	// Test another case, hostname should be reset to NULL when a * is received
	leaseslist = []DHCPLease{
		{
			MACAddress: "00:1A:2B:3C:4D:5E",
			ClientID:   "01:00:1A:2B:3C:4D:5E",
			IPAddress:  "192.168.1.10",
			Hostname:   "device3",
			Expiry:     12340,
		},
		{
			MACAddress: "00:1A:2B:3C:4D:5F",
			ClientID:   "01:00:1A:2B:3C:4D:5F",
			IPAddress:  "192.168.1.11",
			Hostname:   "*",
			Expiry:     56780,
		},
		{
			MACAddress: "00:1A:2B:3C:4D:60",
			ClientID:   "01:00:1A:2B:3C:4D:60",
			IPAddress:  "192.168.1.12",
			Hostname:   "*",
			Expiry:     56780,
		},
	}
	storeDHCPLeases(app, leaseslist, expiryTime)
	records, err = app.FindAllRecords("dhcp_leases")
	assert.Equal(t, nil, err)
	assert.Equal(t, 3, len(records))

	assert.Equal(t, "00:1A:2B:3C:4D:5E", records[0].GetString("mac_address"))
	assert.Equal(t, "192.168.1.10", records[0].GetString("ip_address"))
	assert.Equal(t, "device3", records[0].GetString("hostname"))
	assert.Equal(t, "1970-01-01 03:25:40.000Z", records[0].GetString("expiry"))

	assert.Equal(t, "00:1A:2B:3C:4D:5F", records[1].GetString("mac_address"))
	assert.Equal(t, "192.168.1.11", records[1].GetString("ip_address"))
	assert.Equal(t, "", records[1].GetString("hostname"))
	assert.Equal(t, "1970-01-01 15:46:20.000Z", records[1].GetString("expiry"))

	assert.Equal(t, "00:1A:2B:3C:4D:60", records[2].GetString("mac_address"))
	assert.Equal(t, "192.168.1.12", records[2].GetString("ip_address"))
	assert.Equal(t, "", records[2].GetString("hostname"))
	assert.Equal(t, "1970-01-01 15:46:20.000Z", records[2].GetString("expiry"))

	leaseslist = []DHCPLease{}
	expiryTime, err = types.ParseDateTime("1970-01-01 15:46:20.000Z")
	assert.Equal(t, nil, err)
	storeDHCPLeases(app, leaseslist, expiryTime)
	records, err = app.FindAllRecords("dhcp_leases")
	assert.Equal(t, 2, len(records))
}

// A device with a stale leases file must not wipe the live lease another
// device reported for the same MAC.
func TestDhcpStaleLeaseIgnored(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Equal(t, nil, err)
	defer app.Cleanup()
	setupDhcpLeaseCollection(t, app)

	now, err := types.ParseDateTime("2026-10-27 22:00:00.000Z")
	assert.Equal(t, nil, err)
	live := []DHCPLease{{MACAddress: "00:1A:2B:3C:4D:5E", IPAddress: "10.17.0.117", Hostname: "phone", Expiry: 1793182910}}
	stale := []DHCPLease{{MACAddress: "00:1A:2B:3C:4D:5E", IPAddress: "10.17.0.204", Hostname: "phone", Expiry: 1792816698}}

	storeDHCPLeases(app, live, now)
	storeDHCPLeases(app, stale, now)

	records, err := app.FindAllRecords("dhcp_leases")
	assert.Equal(t, nil, err)
	assert.Equal(t, 1, len(records))
	assert.Equal(t, "10.17.0.117", records[0].GetString("ip_address"))
	assert.Equal(t, "2026-10-28 10:21:50.000Z", records[0].GetString("expiry"))
}

func TestSsidClientSteering(t *testing.T) {
	app, err := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	clientsteeringcollection := setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)

	// Add a wifi record
	w1 := core.NewRecord(wificollection)
	w1.Id = "somethingabcdef"
	w1.Set("ssid", "the_ssid")
	w1.Set("key", "the_key")
	w1.Set("ieee80211r", true)
	w1.Set("encryption", "the_encryption")
	err = app.Save(w1)
	assert.Equal(t, nil, err)

	// Add a wifi record
	w2 := core.NewRecord(wificollection)
	w2.Id = "somethingabctwo"
	w2.Set("ssid", "the_ssid")
	w2.Set("key", "the_key")
	w2.Set("ieee80211r", true)
	w2.Set("encryption", "the_encryption")
	err = app.Save(w2)
	assert.Equal(t, nil, err)

	// Add a client
	c := core.NewRecord(clientcollection)
	c.Id = "somethingclient"
	c.Set("mac_address", "00:11:22:33:44:55")
	err = app.Save(c)
	assert.Equal(t, nil, err)

	// Add a device
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	err = app.Save(d1)
	assert.Equal(t, nil, err)

	// Add a device (unhealthy)
	d2 := core.NewRecord(devicecollection)
	d2.Id = "somethindevice2"
	d2.Set("name", "the_device2")
	d2.Set("health_status", "unhealthy")
	err = app.Save(d2)
	assert.Equal(t, nil, err)

	// Add a device (with 2 wifi)
	d3 := core.NewRecord(devicecollection)
	d3.Id = "somethindevice3"
	d3.Set("name", "the_device3")
	d3.Set("health_status", "healthy")
	err = app.Save(d3)
	assert.Equal(t, nil, err)

	// Whitelist client on wifi 1 @ device 1
	cs := core.NewRecord(clientsteeringcollection)
	cs.Id = "clientsteering1"
	cs.Set("client", c.Id)
	cs.Set("whitelist", []string{d1.Id})
	cs.Set("wifi", w1.Id)
	cs.Set("enable", "Always")
	cs.Set("method", "ssid")
	err = app.Save(cs)
	assert.Equal(t, nil, err)
	assert.Equal(t, []string{d1.Id}, cs.GetStringSlice("whitelist"))

	// Whitelist client on wifi 2
	cs2 := core.NewRecord(clientsteeringcollection)
	cs2.Id = "clientsteering2"
	cs2.Set("client", c.Id)
	cs2.Set("whitelist", []string{d2.Id, d3.Id})
	cs2.Set("wifi", w2.Id)
	cs2.Set("enable", "Always")
	cs2.Set("method", "ssid")
	err = app.Save(cs2)
	assert.Equal(t, nil, err)

	{
		// D1 is whitelisted, add SSID1
		csconfig, err := generateSsidClientSteeringConfig(app, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)

		// D2 is whitelisted, add SSID2
		csconfig, err = generateSsidClientSteeringConfig(app, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabctwo", csconfig[0].Id)

		// D3 is whitelisted, add SSID2
		csconfig, err = generateSsidClientSteeringConfig(app, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabctwo", csconfig[0].Id)
	}

	// Whitelist a second device
	{
		cs.Set("whitelist", []string{d1.Id, d2.Id})
		err = app.Save(cs)
		assert.Equal(t, nil, err)
		assert.Equal(t, []string{d1.Id, d2.Id}, cs.GetStringSlice("whitelist"))

		// D1 is whitelisted, add SSID1
		csconfig, err := generateSsidClientSteeringConfig(app, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)

		// D2 is whitelisted, add SSID2 and SSID1
		csconfig, err = generateSsidClientSteeringConfig(app, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, 2, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)
		assert.Equal(t, "somethingabctwo", csconfig[1].Id)

		// D3 is whitelisted, add SSID2
		csconfig, err = generateSsidClientSteeringConfig(app, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabctwo", csconfig[0].Id)
	}

	// Device 2 is unhealthy
	// Steering should be lifted for wifi1, apply on all APs
	{
		cs.Set("enable", "If all healthy")
		err = app.Save(cs)
		assert.Equal(t, nil, err)
		assert.Equal(t, []string{d1.Id, d2.Id}, cs.GetStringSlice("whitelist"))

		// Add only the unhealthy SSID
		csconfig, err := generateSsidClientSteeringConfig(app, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)

		// Add both SSID
		csconfig, err = generateSsidClientSteeringConfig(app, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, 2, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)
		assert.Equal(t, "somethingabctwo", csconfig[1].Id)

		// Add both SSID
		csconfig, err = generateSsidClientSteeringConfig(app, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, 2, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)
		assert.Equal(t, "somethingabctwo", csconfig[1].Id)
	}

	// Device 2 is unhealthy, device 1 is healthy, steering should be reinstated
	{
		cs.Set("enable", "If any healthy")
		err = app.Save(cs)
		assert.Equal(t, nil, err)
		assert.Equal(t, []string{d1.Id, d2.Id}, cs.GetStringSlice("whitelist"))

		// Whitelisted, don't block
		csconfig, err := generateSsidClientSteeringConfig(app, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)

		// Whitelisted, don't block
		csconfig, err = generateSsidClientSteeringConfig(app, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, 2, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)
		assert.Equal(t, "somethingabctwo", csconfig[1].Id)

		// Add only the healthy SSID
		csconfig, err = generateSsidClientSteeringConfig(app, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabctwo", csconfig[0].Id)
	}
	// Device 2 is unhealthy, device 1 is healthy, steering should remain enabled
	{
		// Whitelisted, don't block
		csconfig, err := generateSsidClientSteeringConfig(app, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)

		// Whitelisted, don't block
		csconfig, err = generateSsidClientSteeringConfig(app, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, 2, len(csconfig))
		assert.Equal(t, "somethingabcdef", csconfig[0].Id)
		assert.Equal(t, "somethingabctwo", csconfig[1].Id)

		// Add only the healthy SSID
		csconfig, err = generateSsidClientSteeringConfig(app, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, 1, len(csconfig))
		assert.Equal(t, "somethingabctwo", csconfig[0].Id)
	}
}

func TestMacClientSteering(t *testing.T) {
	app, err := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	clientsteeringcollection := setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)

	// Add a wifi record
	w1 := core.NewRecord(wificollection)
	w1.Id = "somethingabcdef"
	w1.Set("ssid", "the_ssid")
	w1.Set("key", "the_key")
	w1.Set("ieee80211r", true)
	w1.Set("encryption", "the_encryption")
	err = app.Save(w1)
	assert.Equal(t, nil, err)

	// Add a wifi record
	w2 := core.NewRecord(wificollection)
	w2.Id = "somethingabctwo"
	w2.Set("ssid", "the_ssid")
	w2.Set("key", "the_key")
	w2.Set("ieee80211r", true)
	w2.Set("encryption", "the_encryption")
	err = app.Save(w2)
	assert.Equal(t, nil, err)

	// Add a client
	c := core.NewRecord(clientcollection)
	c.Id = "somethingclient"
	c.Set("mac_address", "00:11:22:33:44:55")
	err = app.Save(c)
	assert.Equal(t, nil, err)

	// Add a device
	d1 := core.NewRecord(devicecollection)
	d1.Id = "somethindevice1"
	d1.Set("name", "the_device1")
	d1.Set("health_status", "healthy")
	err = app.Save(d1)
	assert.Equal(t, nil, err)

	// Add a device
	d2 := core.NewRecord(devicecollection)
	d2.Id = "somethindevice2"
	d2.Set("name", "the_device2")
	d2.Set("health_status", "unhealthy")
	err = app.Save(d2)
	assert.Equal(t, nil, err)

	// Add a device (with 2 wifi)
	d3 := core.NewRecord(devicecollection)
	d3.Id = "somethindevice3"
	d3.Set("name", "the_device3")
	d3.Set("health_status", "healthy")
	err = app.Save(d3)
	assert.Equal(t, nil, err)

	// Whitelist client on wifi 1
	cs := core.NewRecord(clientsteeringcollection)
	cs.Set("client", c.Id)
	cs.Set("whitelist", []string{d1.Id})
	cs.Set("wifi", w1.Id)
	cs.Set("enable", "Always")
	cs.Set("method", "mac blacklist")
	err = app.Save(cs)
	assert.Equal(t, nil, err)
	assert.Equal(t, []string{d1.Id}, cs.GetStringSlice("whitelist"))

	// Whitelist client on wifi 2
	cs2 := core.NewRecord(clientsteeringcollection)
	cs2.Set("client", c.Id)
	cs2.Set("whitelist", []string{d2.Id, d3.Id})
	cs2.Set("wifi", w2.Id)
	cs2.Set("enable", "Always")
	cs2.Set("method", "mac blacklist")
	err = app.Save(cs2)
	assert.Equal(t, nil, err)

	{
		// Whitelisted, don't block
		csconfig, err := generateMacClientSteeringConfig(app, w1, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Not whitelisted, block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, "        option macfilter 'deny'\n        list maclist '00:11:22:33:44:55'\n", csconfig)

		// Not whitelisted, block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, "        option macfilter 'deny'\n        list maclist '00:11:22:33:44:55'\n", csconfig)
	}

	// Whitelist a second device
	{
		cs.Set("whitelist", []string{d1.Id, d2.Id})
		err = app.Save(cs)
		assert.Equal(t, nil, err)
		assert.Equal(t, []string{d1.Id, d2.Id}, cs.GetStringSlice("whitelist"))

		// Whitelisted, don't block
		csconfig, err := generateMacClientSteeringConfig(app, w1, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Whitelisted, don't block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Not whitelisted, block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, "        option macfilter 'deny'\n        list maclist '00:11:22:33:44:55'\n", csconfig)
	}

	// Test the second wifi
	{
		// Not whitelisted, block
		csconfig, err := generateMacClientSteeringConfig(app, w2, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, "        option macfilter 'deny'\n        list maclist '00:11:22:33:44:55'\n", csconfig)

		// Whitelisted, don't block
		csconfig, err = generateMacClientSteeringConfig(app, w2, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Not whitelisted, block
		csconfig, err = generateMacClientSteeringConfig(app, w2, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)
	}

	// Device 2 is unhealthy, steering should be lifted
	{
		cs.Set("enable", "If all healthy")
		err = app.Save(cs)
		assert.Equal(t, nil, err)
		assert.Equal(t, []string{d1.Id, d2.Id}, cs.GetStringSlice("whitelist"))

		// Whitelisted, don't block
		csconfig, err := generateMacClientSteeringConfig(app, w1, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Whitelisted, don't block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Not whitelisted, block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)
	}

	// Device 2 is unhealthy, device 1 is healthy, steering should be reinstated
	{
		cs.Set("enable", "If any healthy")
		err = app.Save(cs)
		assert.Equal(t, nil, err)
		assert.Equal(t, []string{d1.Id, d2.Id}, cs.GetStringSlice("whitelist"))

		// Whitelisted, don't block
		csconfig, err := generateMacClientSteeringConfig(app, w1, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Whitelisted, don't block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Not whitelisted, block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, "        option macfilter 'deny'\n        list maclist '00:11:22:33:44:55'\n", csconfig)
	}

	// Device 2 is unhealthy, device 1 is healthy, steering should remain enabled
	{
		cs.Set("enable", "Always")
		err = app.Save(cs)
		assert.Equal(t, nil, err)
		assert.Equal(t, []string{d1.Id, d2.Id}, cs.GetStringSlice("whitelist"))

		// Whitelisted, don't block
		csconfig, err := generateMacClientSteeringConfig(app, w1, d1)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Whitelisted, don't block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d2)
		assert.Equal(t, err, nil)
		assert.Equal(t, "", csconfig)

		// Not whitelisted, block
		csconfig, err = generateMacClientSteeringConfig(app, w1, d3)
		assert.Equal(t, err, nil)
		assert.Equal(t, "        option macfilter 'deny'\n        list maclist '00:11:22:33:44:55'\n", csconfig)
	}
}

func TestDeviceRebootEvents(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	resourcescollection := setupDeviceResourcesCollection(t, app, devicecollection)

	newDevice := func(name string) *core.Record {
		d := core.NewRecord(devicecollection)
		d.Set("name", name)
		d.Set("health_status", "healthy")
		assert.Nil(t, app.Save(d))
		return d
	}
	d := newDevice("ap1")
	other := newDevice("ap2")

	start := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	addSample := func(device *core.Record, offset time.Duration, uptime int) {
		r := core.NewRecord(resourcescollection)
		r.Set("device", device.Id)
		r.Set("time", start.Add(offset))
		r.Set("uptime", uptime)
		assert.Nil(t, app.Save(r))
	}

	// Before the period, up for a while
	addSample(d, -10*time.Minute, 5000)
	// Rebooted 10s into the period
	addSample(d, 30*time.Second, 20)
	addSample(d, 60*time.Second, 50)
	// No uptime known: not a reboot
	addSample(d, 90*time.Second, 0)
	addSample(d, 120*time.Second, 110)
	// Rebooted during an hour without reports, at 12:50
	addSample(d, time.Hour, 600)
	addSample(d, time.Hour+30*time.Second, 630)
	// The uptime dropped, but claims a boot before the previous sample: the
	// boot is kept right after that sample
	addSample(d, time.Hour+60*time.Second, 500)
	addSample(d, time.Hour+90*time.Second, 530)
	// After the period
	addSample(d, 3*time.Hour, 10)

	// Another device, booted just before the period
	addSample(other, -5*time.Minute, 900)
	addSample(other, 30*time.Second, 100)
	addSample(other, 60*time.Second, 130)

	events, err := deviceRebootEvents(app, d.Id, start, end)
	assert.Nil(t, err)
	assert.Equal(t, []ResourceEvent{
		{Type: "reboot", Time: start.Add(10 * time.Second).Unix()},
		{Type: "reboot", Time: start.Add(50 * time.Minute).Unix()},
		{Type: "reboot", Time: start.Add(time.Hour + 31*time.Second).Unix()},
	}, events)

	// The other device's reboot was before the period
	events, err = deviceRebootEvents(app, other.Id, start, end)
	assert.Nil(t, err)
	assert.Equal(t, []ResourceEvent{}, events)

	// Without the samples before it, the first reboot can't be detected
	events, err = deviceRebootEvents(app, d.Id, start.Add(20*time.Second), end)
	assert.Nil(t, err)
	assert.Equal(t, 2, len(events))

	// A period with nothing in it
	events, err = deviceRebootEvents(app, d.Id, end, end.Add(30*time.Minute))
	assert.Nil(t, err)
	assert.Equal(t, []ResourceEvent{}, events)

	// Up all the time, with a second of jitter between the clock and the
	// uptime, and a gap in the reports: no reboots
	steady := newDevice("ap3")
	for i, jitter := range []int{0, 1, -1, 0, 1, 1, -1, 0} {
		offset := time.Duration(i) * 30 * time.Second
		if i >= 4 {
			offset += time.Hour
		}
		addSample(steady, offset, 7200+int(offset.Seconds())+jitter)
	}
	events, err = deviceRebootEvents(app, steady.Id, start, end)
	assert.Nil(t, err)
	assert.Equal(t, []ResourceEvent{}, events)
}

func callClientApi(t *testing.T, app core.App, handler func(*core.RequestEvent) error, client string, query string) (*httptest.ResponseRecorder, error) {
	event := core.RequestEvent{}
	var err error
	event.Request, err = http.NewRequest("GET", "/api/v1/client?"+query, nil)
	assert.Nil(t, err)
	event.Request.SetPathValue("client", client)
	event.App = app
	rec := httptest.NewRecorder()
	event.Response = rec
	return rec, handler(&event)
}

func TestApiClientResources(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	clientcollection.Fields.Add(&core.TextField{Name: "alias"})
	assert.Nil(t, app.Save(clientcollection))
	devicecollection := setupDeviceCollection(t, app, wificollection)
	resourcescollection := setupDeviceResourcesCollection(t, app, devicecollection)
	clientresourcescollection := setupClientResourcesCollection(t, app, clientcollection, devicecollection)

	newDevice := func(name string) *core.Record {
		d := core.NewRecord(devicecollection)
		d.Set("name", name)
		d.Set("health_status", "healthy")
		assert.Nil(t, app.Save(d))
		return d
	}
	ap1 := newDevice("Garage AP")
	ap2 := newDevice("Living Room AP")
	ap3 := newDevice("Office AP")
	// never reports itself
	ap4 := newDevice("Shed AP")
	newClient := func(mac string, alias string) *core.Record {
		c := core.NewRecord(clientcollection)
		c.Set("mac_address", mac)
		c.Set("alias", alias)
		assert.Nil(t, app.Save(c))
		return c
	}
	phone := newClient("11:22:33:44:55:66", "Phone")
	laptop := newClient("66:55:44:33:22:11", "")
	tv := newClient("aa:bb:cc:dd:ee:ff", "TV")
	gone := newClient("ff:ee:dd:cc:bb:aa", "Gone")
	watch := newClient("12:34:56:78:9a:bc", "Watch")
	lamp := newClient("cb:a9:87:65:43:21", "Lamp")

	start := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	addSample := func(client *core.Record, offset time.Duration, device *core.Record, ssid string, band string, rx int, tx int) {
		r := core.NewRecord(clientresourcescollection)
		r.Set("client", client.Id)
		r.Set("device", device.Id)
		r.Set("ssid", ssid)
		r.Set("band", band)
		// the signal drops 1 dBm every 30 s
		r.Set("signal", -40-int(offset/(30*time.Second)))
		r.Set("time", start.Add(offset))
		r.Set("rx_bytes", rx)
		r.Set("tx_bytes", tx)
		assert.Nil(t, app.Save(r))
	}
	addUptime := func(device *core.Record, offset time.Duration, uptime int) {
		r := core.NewRecord(resourcescollection)
		r.Set("device", device.Id)
		r.Set("time", start.Add(offset))
		r.Set("uptime", uptime)
		assert.Nil(t, app.Save(r))
	}

	// Before the period
	addSample(phone, -30*time.Second, ap1, "Home", "5", 1000, 5000)
	// 20 B/s up, 100 B/s down
	addSample(phone, 0, ap1, "Home", "5", 1600, 8000)
	addSample(phone, 30*time.Second, ap1, "Home", "5", 2200, 11000)
	// Reconnected: the counters restarted
	addSample(phone, 60*time.Second, ap1, "Home", "5", 100, 400)
	// Roamed to the other AP
	addSample(phone, 90*time.Second, ap2, "Home", "5", 50, 60)
	// Switched SSID on that AP, which is on 2.4 GHz
	addSample(phone, 120*time.Second, ap2, "IoT", "2.4", 30, 90)
	// After a gap of a minute
	addSample(phone, 180*time.Second, ap2, "IoT", "2.4", 330, 690)
	// Switched to 5 GHz, same AP and SSID
	addSample(phone, 240*time.Second, ap2, "IoT", "5", 20, 40)
	// After the period
	addSample(phone, 10*time.Minute, ap2, "IoT", "5", 1, 1)
	// A sample stored before the signal was
	unknownSignalAt, err := types.ParseDateTime(start.Add(30 * time.Second))
	assert.Nil(t, err)
	_, err = app.DB().NewQuery("UPDATE client_resources SET signal = 0 WHERE client = {:client} AND time = {:time}").
		Bind(dbx.Params{"client": phone.Id, "time": unknownSignalAt.String()}).Execute()
	assert.Nil(t, err)

	// Other clients, interleaved. The laptop's first sample was stored before
	// the band was: that is no band switch.
	addSample(laptop, 0, ap1, "Home", "", 10, 10)
	addSample(laptop, 30*time.Second, ap1, "Home", "2.4", 40, 70)
	addSample(tv, 60*time.Second, ap1, "Home", "6", 5, 5)
	addSample(gone, -5*time.Minute, ap1, "Home", "5", 5, 5)
	// Gone while its AP reported, back later with restarted counters
	addSample(watch, 0, ap3, "Home", "5", 100, 100)
	addSample(watch, 200*time.Second, ap3, "Home", "5", 10, 20)
	// On an AP that does not report
	addSample(lamp, 0, ap4, "Home", "2.4", 5, 5)

	// The AP the phone roamed to rebooted at 12:02:20, while the phone was on
	// it. The AP it left and one it never used rebooted then too.
	for _, ap := range []*core.Record{ap1, ap2, ap3} {
		addUptime(ap, 100*time.Second, 5000)
		addUptime(ap, 150*time.Second, 10)
	}

	period := fmt.Sprintf("from=%d&to=%d", start.Unix(), start.Add(5*time.Minute).Unix())

	t.Run("traffic per bucket", func(t *testing.T) {
		rec, err := callClientApi(t, app, apiClientResources, phone.Id, period+"&bucket=60")
		assert.Nil(t, err)
		var res struct {
			Client string               `json:"client"`
			Bucket int64                `json:"bucket"`
			Points []ClientTrafficPoint `json:"points"`
			Events []ResourceEvent      `json:"events"`
		}
		assert.Nil(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.Equal(t, phone.Id, res.Client)
		assert.Equal(t, int64(60), res.Bucket)

		signal := func(dBm float64) *float64 { return &dBm }
		expected := []ClientTrafficPoint{
			// the signal of the second sample is unknown
			{Time: start.Unix(), Download: 100, Upload: 20, Signal: signal(-40)},
			// reconnect (400 B, 100 B) and roam (60 B, 50 B), 30 s each
			{Time: start.Unix() + 60, Download: (400.0/30 + 2) / 2, Upload: (100.0/30 + 50.0/30) / 2, Signal: signal(-42.5)},
			{Time: start.Unix() + 120, Download: 3, Upload: 1, Signal: signal(-44)},
			// 600 B down and 300 B up in a minute
			{Time: start.Unix() + 180, Download: 10, Upload: 5, Signal: signal(-46)},
			// restarted counters on the other band
			{Time: start.Unix() + 240, Download: 40.0 / 60, Upload: 20.0 / 60, Signal: signal(-48)},
		}
		assert.Equal(t, len(expected), len(res.Points))
		for i := range expected {
			if i >= len(res.Points) {
				break
			}
			assert.Equal(t, expected[i].Time, res.Points[i].Time, i)
			assert.InDelta(t, expected[i].Download, res.Points[i].Download, 1e-9, i)
			assert.InDelta(t, expected[i].Upload, res.Points[i].Upload, 1e-9, i)
			if assert.NotNil(t, res.Points[i].Signal, i) {
				assert.InDelta(t, *expected[i].Signal, *res.Points[i].Signal, 1e-9, i)
			}
		}

		assert.Equal(t, []ResourceEvent{
			{Type: "reconnect", Time: start.Unix() + 60, Device: ap1.Id, DeviceName: "Garage AP", SSID: "Home", Band: "5"},
			{Type: "roam", Time: start.Unix() + 90, Device: ap2.Id, DeviceName: "Living Room AP", SSID: "Home", Band: "5"},
			{Type: "ssid", Time: start.Unix() + 120, Device: ap2.Id, DeviceName: "Living Room AP", SSID: "IoT", Band: "2.4"},
			{Type: "reboot", Time: start.Unix() + 140, Device: ap2.Id, DeviceName: "Living Room AP"},
			{Type: "band", Time: start.Unix() + 240, Device: ap2.Id, DeviceName: "Living Room AP", SSID: "IoT", Band: "5"},
		}, res.Events)
	})

	clientEvents := func(t *testing.T, client *core.Record) []ResourceEvent {
		rec, err := callClientApi(t, app, apiClientResources, client.Id, period)
		assert.Nil(t, err)
		var res struct {
			Events []ResourceEvent `json:"events"`
		}
		assert.Nil(t, json.Unmarshal(rec.Body.Bytes(), &res))
		return res.Events
	}

	// The phone's gaps hold one report of its AP at most: no disconnects
	// there. The APs report at 100 s and 150 s.
	t.Run("disconnects", func(t *testing.T) {
		// Gone from the Garage AP before it rebooted, so that reboot is not
		// the laptop's
		assert.Equal(t, []ResourceEvent{
			{Type: "disconnect", Time: start.Unix() + 100, Device: ap1.Id, DeviceName: "Garage AP", SSID: "Home", Band: "2.4"},
		}, clientEvents(t, laptop))
		assert.Equal(t, []ResourceEvent{
			{Type: "disconnect", Time: start.Unix() + 100, Device: ap1.Id, DeviceName: "Garage AP", SSID: "Home", Band: "6"},
		}, clientEvents(t, tv))
		assert.Equal(t, []ResourceEvent{
			{Type: "disconnect", Time: start.Unix() + 100, Device: ap3.Id, DeviceName: "Office AP", SSID: "Home", Band: "5"},
			{Type: "reconnect", Time: start.Unix() + 200, Device: ap3.Id, DeviceName: "Office AP", SSID: "Home", Band: "5"},
		}, clientEvents(t, watch))
		// Unknown while the AP does not report
		assert.Equal(t, []ResourceEvent{}, clientEvents(t, lamp))
	})

	t.Run("unknown client", func(t *testing.T) {
		_, err := callClientApi(t, app, apiClientResources, "doesnotexist123", period)
		var apiresponse *router.ApiError
		assert.True(t, errors.As(err, &apiresponse))
		assert.Equal(t, 404, apiresponse.Status)
	})

	t.Run("invalid period", func(t *testing.T) {
		_, err := callClientApi(t, app, apiClientResources, phone.Id, "from=abc")
		var apiresponse *router.ApiError
		assert.True(t, errors.As(err, &apiresponse))
		assert.Equal(t, 400, apiresponse.Status)
	})

	t.Run("total traffic per client", func(t *testing.T) {
		rec, err := callClientApi(t, app, apiClientTraffic, "", period)
		assert.Nil(t, err)
		var res struct {
			Clients []ClientTraffic `json:"clients"`
		}
		assert.Nil(t, json.Unmarshal(rec.Body.Bytes(), &res))
		// by name, without the client that has no samples in the period
		// with the AP and band of their last sample in the period
		assert.Equal(t, []ClientTraffic{
			{Id: laptop.Id, Name: "66:55:44:33:22:11", MAC: "66:55:44:33:22:11", Device: ap1.Id, DeviceName: "Garage AP", Band: "2.4", Download: 60, Upload: 30},
			{Id: lamp.Id, Name: "Lamp", MAC: "cb:a9:87:65:43:21", Device: ap4.Id, DeviceName: "Shed AP", Band: "2.4", Download: 0, Upload: 0},
			{Id: phone.Id, Name: "Phone", MAC: "11:22:33:44:55:66", Device: ap2.Id, DeviceName: "Living Room AP", Band: "5", Download: 3000 + 3000 + 400 + 60 + 90 + 600 + 40, Upload: 600 + 600 + 100 + 50 + 30 + 300 + 20},
			{Id: tv.Id, Name: "TV", MAC: "aa:bb:cc:dd:ee:ff", Device: ap1.Id, DeviceName: "Garage AP", Band: "6", Download: 0, Upload: 0},
			// the counters restarted when it came back
			{Id: watch.Id, Name: "Watch", MAC: "12:34:56:78:9a:bc", Device: ap3.Id, DeviceName: "Office AP", Band: "5", Download: 20, Upload: 10},
		}, res.Clients)
	})

	t.Run("client names", func(t *testing.T) {
		leasecollection := setupDhcpLeaseCollection(t, app)
		addLease := func(client *core.Record, hostname string) {
			r := core.NewRecord(leasecollection)
			r.Set("mac_address", client.GetString("mac_address"))
			r.Set("ip_address", "192.168.1.10")
			r.Set("hostname", hostname)
			assert.Nil(t, app.Save(r))
		}
		removeAlias := func(client *core.Record) {
			client.Set("alias", "")
			assert.Nil(t, app.Save(client))
		}
		// the alias goes first
		addLease(tv, "tv-hostname")
		// then the hostname
		removeAlias(lamp)
		addLease(lamp, "shed-lamp")
		// the MAC address without a hostname in the lease
		removeAlias(watch)
		addLease(watch, "")

		rec, err := callClientApi(t, app, apiClientTraffic, "", period)
		assert.Nil(t, err)
		var res struct {
			Clients []ClientTraffic `json:"clients"`
		}
		assert.Nil(t, json.Unmarshal(rec.Body.Bytes(), &res))
		names := map[string]string{}
		order := []string{}
		for _, c := range res.Clients {
			names[c.Id] = c.Name
			order = append(order, c.Name)
		}
		assert.Equal(t, "TV", names[tv.Id])
		assert.Equal(t, "shed-lamp", names[lamp.Id])
		assert.Equal(t, "12:34:56:78:9a:bc", names[watch.Id])
		// the MAC address without a lease
		assert.Equal(t, "66:55:44:33:22:11", names[laptop.Id])
		// sorted by these names
		assert.Equal(t, []string{"12:34:56:78:9a:bc", "66:55:44:33:22:11", "Phone", "shed-lamp", "TV"}, order)
	})
}

func callApiDeviceResources(t *testing.T, app core.App, device string, query string) (*httptest.ResponseRecorder, error) {
	event := core.RequestEvent{}
	var err error
	event.Request, err = http.NewRequest("GET", "/api/v1/device-resources/"+device+"?"+query, nil)
	assert.Nil(t, err)
	event.Request.SetPathValue("device", device)
	event.App = app
	rec := httptest.NewRecorder()
	event.Response = rec
	return rec, apiDeviceResources(&event)
}

func TestApiDeviceResources(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	resourcescollection := setupDeviceResourcesCollection(t, app, devicecollection)

	newDevice := func(name string) *core.Record {
		d := core.NewRecord(devicecollection)
		d.Set("name", name)
		d.Set("health_status", "healthy")
		assert.Nil(t, app.Save(d))
		return d
	}
	d := newDevice("ap1")
	other := newDevice("ap2")

	start := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	addSample := func(device *core.Record, offset time.Duration, load1 float64, memAvailable int) {
		r := core.NewRecord(resourcescollection)
		r.Set("device", device.Id)
		r.Set("time", start.Add(offset))
		r.Set("load1", load1)
		r.Set("load5", load1/2)
		r.Set("load15", load1/4)
		r.Set("cpus", 2)
		r.Set("mem_total", 1000)
		r.Set("mem_available", memAvailable)
		r.Set("swap_total", 100)
		r.Set("swap_free", 40)
		r.Set("uptime", 1000+int(offset.Seconds()))
		assert.Nil(t, app.Save(r))
	}
	// Two samples in the first minute, one in the second
	addSample(d, 0, 1.0, 600)
	addSample(d, 30*time.Second, 3.0, 400)
	addSample(d, 60*time.Second, 0.5, 900)
	// Outside the requested range, and another device
	addSample(d, -time.Hour, 9.0, 0)
	addSample(other, 0, 9.0, 0)

	type response struct {
		Device string                 `json:"device"`
		From   int64                  `json:"from"`
		To     int64                  `json:"to"`
		Bucket int64                  `json:"bucket"`
		Points []ResourceHistoryPoint `json:"points"`
	}
	query := fmt.Sprintf("from=%d&to=%d", start.Unix(), start.Add(2*time.Minute).Unix())

	{
		_, err := callApiDeviceResources(t, app, "doesnotexist123", query)
		var apiresponse *router.ApiError
		assert.True(t, errors.As(err, &apiresponse))
		assert.Equal(t, 404, apiresponse.Status)
	}

	// 2 minutes over 300 points rounds up to the 30 second minimum
	{
		rec, err := callApiDeviceResources(t, app, d.Id, query)
		assert.Nil(t, err)
		var r response
		assert.Nil(t, json.Unmarshal(rec.Body.Bytes(), &r))
		assert.Equal(t, d.Id, r.Device)
		assert.Equal(t, int64(30), r.Bucket)
		assert.Equal(t, 3, len(r.Points))
	}

	{
		rec, err := callApiDeviceResources(t, app, d.Id, query+"&bucket=60")
		assert.Nil(t, err)
		var r response
		assert.Nil(t, json.Unmarshal(rec.Body.Bytes(), &r))
		assert.Equal(t, int64(60), r.Bucket)
		assert.Equal(t, []ResourceHistoryPoint{
			{Time: start.Unix(), Load1: 2.0, Load5: 1.0, Load15: 0.5, Load1Max: 3.0, Cpus: 2, MemTotal: 1000, MemAvailable: 500, MemUsed: 500, SwapTotal: 100, SwapFree: 40, SwapUsed: 60, Uptime: 1030},
			{Time: start.Unix() + 60, Load1: 0.5, Load5: 0.25, Load15: 0.125, Load1Max: 0.5, Cpus: 2, MemTotal: 1000, MemAvailable: 900, MemUsed: 100, SwapTotal: 100, SwapFree: 40, SwapUsed: 60, Uptime: 1060},
		}, r.Points)
	}

	// No samples gives empty lists, not null
	{
		rec, err := callApiDeviceResources(t, app, other.Id, fmt.Sprintf("from=%d&to=%d", start.Add(time.Hour).Unix(), start.Add(2*time.Hour).Unix()))
		assert.Nil(t, err)
		assert.Contains(t, rec.Body.String(), `"points":[]`)
		assert.Contains(t, rec.Body.String(), `"events":[]`)
	}

	// A reboot is reported as an event
	addSample(d, 90*time.Second, 0.1, 900)
	{
		r := core.NewRecord(resourcescollection)
		r.Set("device", d.Id)
		r.Set("time", start.Add(100*time.Second))
		r.Set("uptime", 5)
		assert.Nil(t, app.Save(r))
		rec, err := callApiDeviceResources(t, app, d.Id, query)
		assert.Nil(t, err)
		assert.Contains(t, rec.Body.String(), fmt.Sprintf(`"events":[{"type":"reboot","t":%d}]`, start.Unix()+95))
	}

	for _, bad := range []string{"from=abc", "to=abc", "bucket=0", "bucket=abc",
		fmt.Sprintf("from=%d&to=%d", start.Unix(), start.Unix())} {
		_, err := callApiDeviceResources(t, app, d.Id, bad)
		var apiresponse *router.ApiError
		assert.True(t, errors.As(err, &apiresponse), bad)
		assert.Equal(t, 400, apiresponse.Status, bad)
	}
}

func TestApiGenerateDeviceStatus(t *testing.T) {
	app, err := tests.NewTestApp()
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)

	event := core.RequestEvent{}
	event.Request, err = http.NewRequest("GET", "/help", strings.NewReader(""))
	event.Request.SetPathValue("mac_address", "AA:Bb:CC:ee:ff:00")
	event.App = app
	rec := httptest.NewRecorder()
	event.Response = rec
	{
		response := apiGenerateDeviceStatus(&event)
		var apiresponse *router.ApiError
		errors.As(response, &apiresponse)
		assert.Equal(t, 404, apiresponse.Status)
		assert.Equal(t, "Device not found.", apiresponse.Message)
	}

	// Add a device record
	m := core.NewRecord(devicecollection)
	m.Id = "somethingabcdef"
	m.Set("mac_address", "AA:BB:CC:EE:FF:00")
	m.Set("health_status", "healthy")
	err = app.Save(m)
	assert.Equal(t, nil, err)

	// Add a device record
	m = core.NewRecord(devicecollection)
	m.Id = "somethingabcddd"
	m.Set("mac_address", "AA:BB:CC:EE:FF:11")
	m.Set("health_status", "unhealthy")
	err = app.Save(m)
	assert.Equal(t, nil, err)

	{
		response := apiGenerateDeviceStatus(&event)
		assert.Equal(t, response, nil)
		httpResponse := rec.Result()
		defer httpResponse.Body.Close()
		body, err := io.ReadAll(httpResponse.Body)
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, httpResponse.StatusCode)
		assert.Equal(t, "on", string(body))
	}
	{

		event := core.RequestEvent{}
		event.Request, err = http.NewRequest("GET", "/help", strings.NewReader(""))
		event.Request.SetPathValue("mac_address", "AA:BB:CC:EE:FF:11")
		event.App = app
		rec := httptest.NewRecorder()
		event.Response = rec
		{
			response := apiGenerateDeviceStatus(&event)
			assert.Equal(t, response, nil)
			httpResponse := rec.Result()
			defer httpResponse.Body.Close()
			body, err := io.ReadAll(httpResponse.Body)
			assert.Equal(t, nil, err)
			assert.Equal(t, 200, httpResponse.StatusCode)
			assert.Equal(t, "off", string(body))
		}
	}

}

func TestGenerateWifiQr(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	w := core.NewRecord(wificollection)
	w.Id = "somethingabcdef"
	w.Set("ssid", "OpenWRT1")
	w.Set("key", "the_key")
	w.Set("ieee80211r", true)
	w.Set("encryption", "the_encryption")
	err = app.Save(w)
	assert.Equal(t, nil, err)

	rawpngbuffer, err := generateWifiQr(w)
	assert.Nil(t, err)
	// Test the QR
	img, err := png.Decode(bytes.NewReader(rawpngbuffer.Bytes()))
	assert.Nil(t, err, "failed to decode png")
	symbols, err := goqr.Recognize(img)
	assert.Nil(t, err, "failed to parse QR")
	assert.Equal(t, len(symbols), 1, "Expect one sybol in the QR")
	output := fmt.Sprintf("%s", symbols[0].Payload)
	assert.Equal(t, "WIFI:S:OpenWRT1;T:WPA;P:the_key;H:false;", output)
}

func TestMaxInt(t *testing.T) {
	assert.Equal(t, 1, maxInt(0, 1))
	assert.Equal(t, 5, maxInt(-123, 5))
	assert.Equal(t, 3, maxInt(1, 3))
	assert.Equal(t, -999, maxInt(-1000, -999))
}

func TestIsValidVlanNumber(t *testing.T) {
	assert.Equal(t, false, isValidVlanNumber(-1))
	assert.Equal(t, false, isValidVlanNumber(0))
	assert.Equal(t, false, isValidVlanNumber(4095))

	assert.Equal(t, true, isValidVlanNumber(1))
	assert.Equal(t, true, isValidVlanNumber(100))
	assert.Equal(t, true, isValidVlanNumber(4094))
}

func TestGenerateHostApdVlanMap(t *testing.T) {
	vlans := []*core.Record{}
	assert.Equal(t, "", generateHostApdVlanMap(vlans))

	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	iot_vlan := core.NewRecord(vlancollection)
	iot_vlan.Id = "zzzzziotvlan300"
	iot_vlan.Set("name", "iot")
	iot_vlan.Set("number", "300")
	err = app.Save(iot_vlan)
	assert.Equal(t, nil, err)

	lan_vlan := core.NewRecord(vlancollection)
	lan_vlan.Id = "zzzzzlanvlan200"
	lan_vlan.Set("name", "lan")
	lan_vlan.Set("number", "200")
	err = app.Save(lan_vlan)
	assert.Equal(t, nil, err)

	expectedconfig := `
config wifi-vlan 'wifi_vlan_200'
        option name '200'
        option network 'lan'
        option vid '200'

config wifi-vlan 'wifi_vlan_300'
        option name '300'
        option network 'iot'
        option vid '300'
`
	// Wrong order, should be ordered by VLAN number
	vlans = []*core.Record{iot_vlan, lan_vlan}
	assert.Equal(t, expectedconfig, generateHostApdVlanMap(vlans))

	// A VLAN without a number should not be added.
	wan_vlan := core.NewRecord(vlancollection)
	wan_vlan.Id = "zzzzzlanvlan000"
	wan_vlan.Set("name", "wan")
	err = app.Save(wan_vlan)
	assert.Equal(t, nil, err)

	// Wrong order, should be ordered by VLAN number
	vlans = []*core.Record{iot_vlan, lan_vlan, wan_vlan}
	assert.Equal(t, expectedconfig, generateHostApdVlanMap(vlans))

	// Now test the full thing
	config := generateHostApdVlanConfig(app)
	assert.Equal(t, expectedconfig, config)
}
func TestGenerateHostApdPsk(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()
	clientcollection := setupClientsCollection(t, app)
	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientpskcollection := setupClientPskCollection(t, app, clientcollection, vlancollection, wificollection)

	// Dummy wifi
	w1 := core.NewRecord(wificollection)
	w1.Id = "somethingabcd01"
	w1.Set("ssid", "OpenWRT1")
	w1.Set("key", "the_key")
	w1.Set("ieee80211r", true)
	w1.Set("encryption", "the_encryption")
	err = app.Save(w1)
	assert.Equal(t, nil, err)

	// Dummy wifi
	w2 := core.NewRecord(wificollection)
	w2.Id = "somethingabcd02"
	w2.Set("ssid", "OpenWRT2")
	w2.Set("ieee80211r", true)
	w2.Set("key", "the_key")
	w2.Set("encryption", "the_encryption")
	err = app.Save(w2)
	assert.Equal(t, nil, err)

	// Simplest case: no client specified
	psk1 := core.NewRecord(clientpskcollection)
	psk1.Id = "somethingapsk01"
	psk1.Set("password", "aaaabbbb")
	psk1.Set("wifi", w1.Id)
	err = app.Save(psk1)
	assert.Nil(t, err)

	assert.Equal(t, `
config wifi-station 'psk_somethingapsk01_something_0'
        option iface 'something'
        option key 'aaaabbbb'
        option mac '00:00:00:00:00:00'
`, generateHostApdPsk(app, []*core.Record{psk1}, "something"))

	// Specify one client
	c1 := core.NewRecord(clientcollection)
	c1.Id = "zzzzzzzzclient1"
	c1.Set("mac_address", "11:aa:bb:cc:dd:ee")
	err = app.Save(c1)
	assert.Nil(t, err)

	// One client specified
	psk2 := core.NewRecord(clientpskcollection)
	psk2.Id = "somethingapsk02"
	psk2.Set("password", "aaaacccc")
	psk2.Set("clients", []string{c1.Id})
	psk2.Set("wifi", w1.Id)
	err = app.Save(psk2)
	assert.Nil(t, err)

	// Specify one client
	c2 := core.NewRecord(clientcollection)
	c2.Id = "zzzzzzzzclient2"
	c2.Set("mac_address", "22:aa:bb:cc:dd:ee")
	err = app.Save(c2)
	assert.Nil(t, err)

	// Two clients specified(wrong order, need sorting)
	psk2.Set("clients", []string{c2.Id, c1.Id})
	err = app.Save(psk2)
	assert.Nil(t, err)
	wifi_psk_config1 := `
config wifi-station 'psk_somethingapsk01_wifi_1_0'
        option iface 'wifi_1'
        option key 'aaaabbbb'
        option mac '00:00:00:00:00:00'

config wifi-station 'psk_somethingapsk02_wifi_1_0'
        option iface 'wifi_1'
        option key 'aaaacccc'
        option mac '11:aa:bb:cc:dd:ee'

config wifi-station 'psk_somethingapsk02_wifi_1_1'
        option iface 'wifi_1'
        option key 'aaaacccc'
        option mac '22:aa:bb:cc:dd:ee'
`
	// Verify the wifi 1 configuration
	assert.Equal(t, wifi_psk_config1, generateHostApdPsk(app, []*core.Record{psk1, psk2}, "wifi_1"))
	assert.Equal(t, wifi_psk_config1, generateHostApdPskForWifi(app, w1, "wifi_1"))

	// Nothing configured for wifi 2 at this moment
	assert.Equal(t, "", generateHostApdPskForWifi(app, w2, "wifi_1"))

	// One client specified
	psk3 := core.NewRecord(clientpskcollection)
	psk3.Id = "somethingapsk03"
	psk3.Set("password", "dddddddd")
	psk3.Set("wifi", w2.Id)
	err = app.Save(psk3)
	assert.Nil(t, err)

	assert.Equal(t, wifi_psk_config1, generateHostApdPskForWifi(app, w1, "wifi_1"))
	assert.Equal(t, `
config wifi-station 'psk_somethingapsk03_wifi_2_0'
        option iface 'wifi_2'
        option key 'dddddddd'
        option mac '00:00:00:00:00:00'
`, generateHostApdPskForWifi(app, w2, "wifi_2"))

	// Dummy wifi
	w3 := core.NewRecord(wificollection)
	w3.Id = "somethingabcd03"
	w3.Set("ssid", "OpenWRT2")
	w3.Set("ieee80211r", true)
	w3.Set("key", "the_key")
	w3.Set("encryption", "the_encryption")
	err = app.Save(w3)
	assert.Nil(t, err)

	// Add a VLAN
	iot_vlan := core.NewRecord(vlancollection)
	iot_vlan.Id = "zzzzziotvlan300"
	iot_vlan.Set("name", "iot")
	iot_vlan.Set("number", "300")
	err = app.Save(iot_vlan)
	assert.Nil(t, err)

	psk3.Set("vlan", iot_vlan.Id)
	err = app.Save(psk3)
	assert.Nil(t, err)
	assert.Equal(t, `
config wifi-station 'psk_somethingapsk03_wifi_2_0'
        option iface 'wifi_2'
        option key 'dddddddd'
        option mac '00:00:00:00:00:00'
        option vid '300'
`, generateHostApdPskForWifi(app, w2, "wifi_2"))

	// The same wifi on multiple radios must yield distinct UCI sections,
	// otherwise UCI merges them and only the last radio keeps the PSK.
	radio0 := generateHostApdPskForWifi(app, w2, "wifi_2_radio0")
	radio1 := generateHostApdPskForWifi(app, w2, "wifi_2_radio1")
	assert.Contains(t, radio0, "config wifi-station 'psk_somethingapsk03_wifi_2_radio0_0'\n")
	assert.Contains(t, radio1, "config wifi-station 'psk_somethingapsk03_wifi_2_radio1_0'\n")
}

func setupWifiApsCollection(t *testing.T, app core.App, devicecollection *core.Collection, wificollection *core.Collection) *core.Collection {
	col := core.NewBaseCollection("wifi_aps")
	col.Fields.Add(&core.RelationField{
		Name:          "device",
		Required:      false,
		MaxSelect:     99,
		CascadeDelete: false,
		CollectionId:  devicecollection.Id,
	})
	col.Fields.Add(&core.RelationField{
		Name:          "wifi",
		Required:      false,
		MaxSelect:     99,
		CascadeDelete: false,
		CollectionId:  wificollection.Id,
	})
	col.Fields.Add(&core.SelectField{
		Name:      "band",
		Required:  false,
		MaxSelect: 3,
		Values:    []string{"2.4", "5", "6"},
	})
	col.Fields.Add(&core.TextField{
		Name:    "mobility_domain",
		Max:     4,
		Pattern: "^([0-9a-fA-F]{4})?$",
	})
	col.Fields.Add(&core.AutodateField{
		Name:     "created",
		OnCreate: true,
	})
	err := app.Save(col)
	assert.Equal(t, nil, err)
	return col
}

// TestGenerateWifiConfigsRadioMapping covers which radios an SSID lands on. The
// band used to come from the stored frequency alone, so a radio discovered
// while idle - no frequency, band adopted from the device - got no wifi-iface.
func TestGenerateWifiConfigsRadioMapping(t *testing.T) {
	type radioSpec struct {
		index      int
		frequency  int
		band       string
		autoFreq   bool
		enabled    bool
		freqlist   []int
		noRadioRow bool
	}

	cases := []struct {
		name    string
		radios  []radioSpec
		apBands []string
		want    []int // radio indices that must carry the SSID
	}{
		{
			// The reported bug: idle at discovery, so no frequency, but the
			// device's own band was adopted.
			name:    "band only",
			radios:  []radioSpec{{index: 0, band: "6", autoFreq: true, enabled: true}},
			apBands: []string{"6"},
			want:    []int{0},
		},
		{
			name:    "pinned frequency still maps",
			radios:  []radioSpec{{index: 0, frequency: 5180, enabled: true}},
			apBands: []string{"5"},
			want:    []int{0},
		},
		{
			// Neither frequency nor band, but the freqlist is unambiguous.
			name:    "single advertised band",
			radios:  []radioSpec{{index: 0, autoFreq: true, enabled: true, freqlist: []int{5180, 5200}}},
			apBands: []string{"5"},
			want:    []int{0},
		},
		{
			// openwrt-garage: radio0 and radio2 are both 5 GHz.
			name: "two radios on one band",
			radios: []radioSpec{
				{index: 0, band: "5", autoFreq: true, enabled: true},
				{index: 1, band: "2.4", autoFreq: true, enabled: true},
				{index: 2, band: "5", autoFreq: true, enabled: true},
			},
			apBands: []string{"5"},
			want:    []int{0, 2},
		},
		{
			name: "disabled radio is skipped",
			radios: []radioSpec{
				{index: 0, band: "5", autoFreq: true, enabled: false},
				{index: 1, band: "5", autoFreq: true, enabled: true},
			},
			apBands: []string{"5"},
			want:    []int{1},
		},
		{
			// No row at all: nothing is known, so the SSID is emitted anyway.
			name:    "no radio row",
			radios:  []radioSpec{{index: 0, noRadioRow: true}},
			apBands: []string{"6"},
			want:    []int{0},
		},
		{
			// A switchable radio that is not pinned to a band has both, so an
			// SSID wanting either one lands on it.
			name:    "multiple advertised bands",
			radios:  []radioSpec{{index: 0, autoFreq: true, enabled: true, freqlist: []int{2412, 5180}}},
			apBands: []string{"5"},
			want:    []int{0},
		},
		{
			// ... but not one wanting a band it does not have.
			name:    "advertised bands do not include the wanted one",
			radios:  []radioSpec{{index: 0, autoFreq: true, enabled: true, freqlist: []int{2412, 5180}}},
			apBands: []string{"6"},
			want:    nil,
		},
		{
			// A pinned band wins over what the freqlist advertises.
			name:    "pinned band beats advertised",
			radios:  []radioSpec{{index: 0, band: "2.4", autoFreq: true, enabled: true, freqlist: []int{2412, 5180}}},
			apBands: []string{"5"},
			want:    nil,
		},
		{
			// A row that exists but resolves to no band carries nothing.
			name:    "unresolvable band",
			radios:  []radioSpec{{index: 0, autoFreq: true, enabled: true}},
			apBands: []string{"5"},
			want:    nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, err := tests.NewTestApp()
			assert.Nil(t, err)
			defer app.Cleanup()

			vlancollection := setupVlanCollection(t, app)
			wificollection := setupWifiCollection(t, app, vlancollection)
			devicecollection := setupDeviceCollection(t, app, wificollection)
			radiocollection := setupRadioCollection(t, app, devicecollection)
			freqcollection := setupRadioFrequenciesCollection(t, app, devicecollection)
			wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

			device := core.NewRecord(devicecollection)
			device.Set("name", "test_device")
			device.Set("health_status", "healthy")
			assert.Nil(t, app.Save(device))

			w := core.NewRecord(wificollection)
			w.Set("ssid", "test_ssid")
			w.Set("key", "test_key")
			w.Set("encryption", "psk2")
			w.Set("ieee80211r", true)
			w.Set("enabled", true)
			assert.Nil(t, app.Save(w))

			ap := core.NewRecord(wifiapscollection)
			ap.Set("device", device.Id)
			ap.Set("wifi", w.Id)
			ap.Set("band", tc.apBands)
			assert.Nil(t, app.Save(ap))

			for _, r := range tc.radios {
				for _, freq := range r.freqlist {
					f := core.NewRecord(freqcollection)
					f.Set("device", device.Id)
					f.Set("radio", r.index)
					f.Set("channel", 1)
					f.Set("frequency", freq)
					assert.Nil(t, app.Save(f))
				}
				if r.noRadioRow {
					continue
				}
				rec := core.NewRecord(radiocollection)
				rec.Set("device", device.Id)
				rec.Set("radio", r.index)
				rec.Set("tx_power_mode", "auto")
				rec.Set("enabled", r.enabled)
				rec.Set("auto_frequency", r.autoFreq)
				if r.frequency > 0 {
					rec.Set("frequency", r.frequency)
				}
				if r.band != "" {
					rec.Set("band", r.band)
				}
				assert.Nil(t, app.Save(rec))
			}

			out, _ := generateWifiConfigs([]WifiRecord{{Record: w}}, uint(len(tc.radios)), app, device)

			for _, r := range tc.radios {
				want := false
				for _, idx := range tc.want {
					if idx == r.index {
						want = true
					}
				}
				got := strings.Contains(out, fmt.Sprintf("option device 'radio%d'\n", r.index))
				assert.Equal(t, want, got, "radio%d", r.index)
			}
		})
	}
}

func TestIsWifiEnabledOnBand(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

	// Add a device
	device := core.NewRecord(devicecollection)
	device.Set("name", "test_device")
	device.Set("health_status", "healthy")
	err = app.Save(device)
	assert.Nil(t, err)

	// Add a wifi record
	w := core.NewRecord(wificollection)
	w.Set("ssid", "test_ssid")
	w.Set("key", "test_key")
	w.Set("encryption", "psk2")
	w.Set("ieee80211r", true)
	w.Set("enabled", true)
	err = app.Save(w)
	assert.Nil(t, err)
	wr := WifiRecord{Record: w}

	// Add another wifi record (no wifi_aps entry)
	w2 := core.NewRecord(wificollection)
	w2.Set("ssid", "other_ssid")
	w2.Set("key", "other_key")
	w2.Set("encryption", "psk2")
	w2.Set("ieee80211r", true)
	w2.Set("enabled", true)
	err = app.Save(w2)
	assert.Nil(t, err)
	wr2 := WifiRecord{Record: w2}

	// Add a wifi_aps record enabling the wifi on 2.4 and 5
	ap := core.NewRecord(wifiapscollection)
	ap.Set("device", device.Id)
	ap.Set("wifi", w.Id)
	ap.Set("band", []string{"2.4", "5"})
	err = app.Save(ap)
	assert.Nil(t, err)

	// Returns true when band matches
	assert.True(t, isWifiEnabledOnBand(wr, "2.4", device, app))
	assert.True(t, isWifiEnabledOnBand(wr, "5", device, app))

	// Returns false when band is not in the list
	assert.False(t, isWifiEnabledOnBand(wr, "6", device, app))

	// Returns false when no wifi_aps record exists for the wifi
	assert.False(t, isWifiEnabledOnBand(wr2, "2.4", device, app))

	// Multiple devices + multiple SSIDs in one wifi_aps record
	device2 := core.NewRecord(devicecollection)
	device2.Set("name", "test_device2")
	device2.Set("health_status", "healthy")
	err = app.Save(device2)
	assert.Nil(t, err)

	device3 := core.NewRecord(devicecollection)
	device3.Set("name", "test_device3")
	device3.Set("health_status", "healthy")
	err = app.Save(device3)
	assert.Nil(t, err)

	w3 := core.NewRecord(wificollection)
	w3.Set("ssid", "shared_ssid")
	w3.Set("key", "shared_key")
	w3.Set("encryption", "psk2")
	w3.Set("ieee80211r", true)
	w3.Set("enabled", true)
	err = app.Save(w3)
	assert.Nil(t, err)
	wr3 := WifiRecord{Record: w3}

	// One record covers two devices and two SSIDs on band 2.4 only
	ap2 := core.NewRecord(wifiapscollection)
	ap2.Set("device", []string{device2.Id, device3.Id})
	ap2.Set("wifi", []string{w2.Id, w3.Id})
	ap2.Set("band", []string{"2.4"})
	err = app.Save(ap2)
	assert.Nil(t, err)

	// Both devices can see both SSIDs on 2.4
	assert.True(t, isWifiEnabledOnBand(wr2, "2.4", device2, app))
	assert.True(t, isWifiEnabledOnBand(wr3, "2.4", device2, app))
	assert.True(t, isWifiEnabledOnBand(wr2, "2.4", device3, app))
	assert.True(t, isWifiEnabledOnBand(wr3, "2.4", device3, app))

	// Band 5 is not in the record
	assert.False(t, isWifiEnabledOnBand(wr2, "5", device2, app))
	assert.False(t, isWifiEnabledOnBand(wr3, "5", device3, app))

	// device (the original one) is not in this record, so it cannot see w2/w3 via ap2
	assert.False(t, isWifiEnabledOnBand(wr2, "2.4", device, app))
	assert.False(t, isWifiEnabledOnBand(wr3, "2.4", device, app))
}

// TestGenerateWifiConfigsRnr verifies that lower-band interfaces advertise a
// co-located 6GHz BSS via Reduced Neighbor Report (option rnr '1'), so 6GHz
// clients can discover it without an explicit 6GHz scan - see
// docs/content/en/docs/6_ghz_wifi.md. The 6GHz interface itself must never
// carry the option, since RNR only makes sense on the bands a client
// actually scans.
func TestGenerateWifiConfigsRnr(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	radiocollection := setupRadioCollection(t, app, devicecollection)
	wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

	device := core.NewRecord(devicecollection)
	device.Set("name", "test_device")
	device.Set("health_status", "healthy")
	assert.Nil(t, app.Save(device))

	w := core.NewRecord(wificollection)
	w.Set("ssid", "test_ssid")
	w.Set("key", "test_key")
	w.Set("encryption", "psk2+ccmp")
	w.Set("ieee80211r", true)
	w.Set("enabled", true)
	assert.Nil(t, app.Save(w))
	wr := WifiRecord{Record: w}

	ap := core.NewRecord(wifiapscollection)
	ap.Set("device", device.Id)
	ap.Set("wifi", w.Id)
	ap.Set("band", []string{"2.4", "5", "6"})
	assert.Nil(t, app.Save(ap))

	// radio0 = 2.4GHz, radio1 = 5GHz, radio2 = 6GHz, all enabled.
	radio0 := core.NewRecord(radiocollection)
	radio0.Set("device", device.Id)
	radio0.Set("radio", 0)
	radio0.Set("frequency", 2412)
	radio0.Set("tx_power_mode", "auto")
	radio0.Set("enabled", true)
	assert.Nil(t, app.Save(radio0))

	radio1 := core.NewRecord(radiocollection)
	radio1.Set("device", device.Id)
	radio1.Set("radio", 1)
	radio1.Set("frequency", 5180)
	radio1.Set("tx_power_mode", "auto")
	radio1.Set("enabled", true)
	assert.Nil(t, app.Save(radio1))

	radio2 := core.NewRecord(radiocollection)
	radio2.Set("device", device.Id)
	radio2.Set("radio", 2)
	radio2.Set("frequency", 6115)
	radio2.Set("tx_power_mode", "auto")
	radio2.Set("enabled", true)
	assert.Nil(t, app.Save(radio2))

	output, _ := generateWifiConfigs([]WifiRecord{wr}, 3, app, device)

	radio0Config := extractWifiIfaceBlock(t, output, "wifi_0_radio0")
	radio1Config := extractWifiIfaceBlock(t, output, "wifi_0_radio1")
	radio2Config := extractWifiIfaceBlock(t, output, "wifi_0_radio2")

	assert.Contains(t, radio0Config, "        option rnr '1'\n")
	assert.Contains(t, radio1Config, "        option rnr '1'\n")
	assert.NotContains(t, radio2Config, "option rnr")

	// The 6GHz interface must still get the mandatory SAE upgrade.
	assert.Contains(t, radio2Config, "option encryption 'sae'\n")

	// Disabling the 6GHz radio removes the sibling entirely: no rnr anywhere.
	radio2.Set("enabled", false)
	assert.Nil(t, app.Save(radio2))

	output, _ = generateWifiConfigs([]WifiRecord{wr}, 3, app, device)
	assert.NotContains(t, output, "option rnr")
}

// TestGenerateWifiConfigsMobilityDomain verifies that the 802.11r mobility
// domain can be shared by all bands or split per band via separate wifi_aps
// records.
func TestGenerateWifiConfigsMobilityDomain(t *testing.T) {
	type apSpec struct {
		bands  []string
		domain string
	}
	cases := []struct {
		name     string
		ft       bool
		aps      []apSpec
		expected []string // per radio: 2.4, 5; "" means no option
	}{
		{"unset", true, []apSpec{{[]string{"2.4", "5"}, ""}}, []string{"", ""}},
		{"shared", true, []apSpec{{[]string{"2.4", "5"}, "a1b2"}}, []string{"a1b2", "a1b2"}},
		{"split per band", true, []apSpec{{[]string{"2.4"}, "a1b2"}, {[]string{"5"}, "c3d4"}}, []string{"a1b2", "c3d4"}},
		{"one band only", true, []apSpec{{[]string{"2.4"}, ""}, {[]string{"5"}, "c3d4"}}, []string{"", "c3d4"}},
		{"802.11r disabled", false, []apSpec{{[]string{"2.4", "5"}, "a1b2"}}, []string{"", ""}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, err := tests.NewTestApp()
			assert.Nil(t, err)
			defer app.Cleanup()

			vlancollection := setupVlanCollection(t, app)
			wificollection := setupWifiCollection(t, app, vlancollection)
			clientcollection := setupClientsCollection(t, app)
			devicecollection := setupDeviceCollection(t, app, wificollection)
			setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
			radiocollection := setupRadioCollection(t, app, devicecollection)
			wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

			device := core.NewRecord(devicecollection)
			device.Set("name", "test_device")
			device.Set("health_status", "healthy")
			assert.Nil(t, app.Save(device))

			w := core.NewRecord(wificollection)
			w.Set("ssid", "test_ssid")
			w.Set("key", "test_key")
			w.Set("encryption", "psk2+ccmp")
			w.Set("ieee80211r", true)
			w.Set("enabled", true)
			assert.Nil(t, app.Save(w))
			w.Set("ieee80211r", tc.ft)

			for _, spec := range tc.aps {
				ap := core.NewRecord(wifiapscollection)
				ap.Set("device", device.Id)
				ap.Set("wifi", w.Id)
				ap.Set("band", spec.bands)
				ap.Set("mobility_domain", spec.domain)
				assert.Nil(t, app.Save(ap))
			}

			for i, frequency := range []int{2412, 5180} {
				radio := core.NewRecord(radiocollection)
				radio.Set("device", device.Id)
				radio.Set("radio", i)
				radio.Set("frequency", frequency)
				radio.Set("tx_power_mode", "auto")
				radio.Set("enabled", true)
				assert.Nil(t, app.Save(radio))
			}

			output, _ := generateWifiConfigs([]WifiRecord{{Record: w}}, 2, app, device)
			for i, domain := range tc.expected {
				block := extractWifiIfaceBlock(t, output, fmt.Sprintf("wifi_0_radio%d", i))
				if domain == "" {
					assert.NotContains(t, block, "option mobility_domain")
				} else {
					assert.Contains(t, block, fmt.Sprintf("        option mobility_domain '%s'\n", domain))
				}
			}
		})
	}
}

func TestValidateWifiApsMobilityDomain(t *testing.T) {
	collection := core.NewBaseCollection("wifi_aps")
	collection.Fields.Add(&core.TextField{Name: "mobility_domain"})

	validate := func(domain string) error {
		r := core.NewRecord(collection)
		r.Set("mobility_domain", domain)
		return validateWifiApsMobilityDomain(r)
	}

	for _, domain := range []string{"", "a1b2", "A1B2", "0000", "ffff"} {
		assert.Nil(t, validate(domain), "%q should be valid", domain)
	}

	for _, domain := range []string{"a1b", "a1b2c", "g1b2", "0xa1", "a1 2", " a1b2", "a1b2\n"} {
		err := validate(domain)
		var apiErr *router.ApiError
		if !assert.True(t, errors.As(err, &apiErr), "%q should be invalid", domain) {
			continue
		}
		errs, ok := apiErr.RawData().(validation.Errors)
		assert.True(t, ok)
		assert.Contains(t, errs["mobility_domain"].Error(), "exactly 4 hexadecimal characters")
	}
}

func TestValidateWifiApsOverlap(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

	newDevice := func(name string) string {
		d := core.NewRecord(devicecollection)
		d.Set("name", name)
		d.Set("health_status", "healthy")
		assert.Nil(t, app.Save(d))
		return d.Id
	}
	newWifi := func(ssid string) string {
		w := core.NewRecord(wificollection)
		w.Set("ssid", ssid)
		w.Set("key", "test_key")
		w.Set("encryption", "psk2+ccmp")
		w.Set("ieee80211r", true)
		w.Set("enabled", true)
		assert.Nil(t, app.Save(w))
		return w.Id
	}
	d1, d2, d3 := newDevice("ap1"), newDevice("ap2"), newDevice("ap3")
	w1, w2, w3 := newWifi("home"), newWifi("guest"), newWifi("iot")

	newAp := func(devices, wifis, bands []string) *core.Record {
		r := core.NewRecord(wifiapscollection)
		r.Set("device", devices)
		r.Set("wifi", wifis)
		r.Set("band", bands)
		return r
	}

	existing := newAp([]string{d1, d2}, []string{w1, w2}, []string{"2.4"})
	assert.Nil(t, validateWifiApsOverlap(app, existing))
	assert.Nil(t, app.Save(existing))

	// Overlaps are fine as long as neither record sets a mobility domain.
	overlapping := newAp([]string{d1}, []string{w1}, []string{"2.4"})
	assert.Nil(t, validateWifiApsOverlap(app, overlapping))

	// Only the new record sets one.
	overlapping.Set("mobility_domain", "c3d4")
	assert.Error(t, validateWifiApsOverlap(app, overlapping))

	// Updating a record must not conflict with itself.
	existing.Set("mobility_domain", "a1b2")
	assert.Nil(t, validateWifiApsOverlap(app, existing))
	assert.Nil(t, app.Save(existing))

	// From here on only the existing record sets one.

	// Differing in just one of band, SSID or device is enough.
	assert.Nil(t, validateWifiApsOverlap(app, newAp([]string{d1, d2}, []string{w1, w2}, []string{"5"})))
	assert.Nil(t, validateWifiApsOverlap(app, newAp([]string{d1}, []string{w3}, []string{"2.4"})))
	assert.Nil(t, validateWifiApsOverlap(app, newAp([]string{d3}, []string{w1}, []string{"2.4"})))

	// A partial overlap in all three is rejected, naming the conflict.
	err = validateWifiApsOverlap(app, newAp([]string{d3, d2}, []string{w3, w2}, []string{"5", "2.4"}))
	var apiErr *router.ApiError
	assert.True(t, errors.As(err, &apiErr))
	errs, ok := apiErr.RawData().(validation.Errors)
	assert.True(t, ok)
	assert.Contains(t, errs, "band")
	assert.Contains(t, errs["band"].Error(), `SSID "guest" on device "ap2" is already configured for 2.4 GHz`)

	// Editing a valid record into an overlap is rejected too.
	other := newAp([]string{d1}, []string{w1}, []string{"5"})
	assert.Nil(t, app.Save(other))
	other.Set("band", []string{"2.4", "5"})
	assert.Error(t, validateWifiApsOverlap(app, other))
}

// extractWifiIfaceBlock returns the "config wifi-iface" block for the given
// interface name out of a generated multi-interface config, for assertions
// that must not accidentally match another interface's options.
func extractWifiIfaceBlock(t *testing.T, output, ifaceName string) string {
	t.Helper()
	marker := fmt.Sprintf("config wifi-iface '%s'", ifaceName)
	start := strings.Index(output, marker)
	assert.GreaterOrEqual(t, start, 0, "missing %s in output", ifaceName)
	rest := output[start+len(marker):]
	end := strings.Index(rest, "\nconfig ")
	if end == -1 {
		return rest
	}
	return rest[:end]
}

func TestGenerateWifiConfigsRadioNotInCollection(t *testing.T) {
	app, err := tests.NewTestApp()
	assert.Nil(t, err)
	defer app.Cleanup()

	vlancollection := setupVlanCollection(t, app)
	wificollection := setupWifiCollection(t, app, vlancollection)
	clientcollection := setupClientsCollection(t, app)
	devicecollection := setupDeviceCollection(t, app, wificollection)
	setupClientSteeringCollection(t, app, clientcollection, devicecollection, wificollection)
	setupRadioCollection(t, app, devicecollection)
	wifiapscollection := setupWifiApsCollection(t, app, devicecollection, wificollection)

	// Add a device with 1 radio
	device := core.NewRecord(devicecollection)
	device.Set("name", "test_device")
	device.Set("health_status", "healthy")
	device.Set("numradios", 1)
	err = app.Save(device)
	assert.Nil(t, err)

	// Add a wifi record
	w := core.NewRecord(wificollection)
	w.Set("ssid", "test_ssid")
	w.Set("key", "test_key")
	w.Set("encryption", "psk2")
	w.Set("ieee80211r", true)
	w.Set("enabled", true)
	err = app.Save(w)
	assert.Nil(t, err)
	wr := WifiRecord{Record: w}

	// Add a wifi_aps record enabling the wifi on 2.4
	ap := core.NewRecord(wifiapscollection)
	ap.Set("device", device.Id)
	ap.Set("wifi", w.Id)
	ap.Set("band", []string{"2.4"})
	err = app.Save(ap)
	assert.Nil(t, err)

	// No radio records exist in the radios collection for this device.
	// generateWifiConfigs should still produce output for radio 0 because
	// the band check is skipped when no radio record is found.
	output, _ := generateWifiConfigs([]WifiRecord{wr}, 1, app, device)
	assert.NotEmpty(t, output)
	assert.Contains(t, output, "wifi_0_radio0")
}

func TestCreateConfigTarHotplugScript(t *testing.T) {
	// The embed must have populated the script.
	assert.NotEmpty(t, dumpRadiosScript)
	assert.True(t, strings.HasPrefix(dumpRadiosScript, "#!"))

	const hotplugPath = "etc/hotplug.d/openwisp/opensoho"
	files := map[string]string{
		hotplugPath:           dumpRadiosScript,
		"etc/config/openwisp": "config foo\n",
	}

	blob, checksum, err := createConfigTar(files)
	assert.NoError(t, err)
	assert.NotEmpty(t, checksum)

	gz, err := gzip.NewReader(bytes.NewReader(blob))
	assert.NoError(t, err)
	tr := tar.NewReader(gz)

	modes := map[string]int64{}
	contents := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		data, err := io.ReadAll(tr)
		assert.NoError(t, err)
		modes[hdr.Name] = hdr.Mode
		contents[hdr.Name] = string(data)
	}

	// Hotplug script is present, executable, and byte-identical to the embed.
	assert.Contains(t, modes, hotplugPath)
	assert.Equal(t, int64(0755), modes[hotplugPath])
	assert.Equal(t, dumpRadiosScript, contents[hotplugPath])

	// Ordinary config files stay non-executable.
	assert.Equal(t, int64(0644), modes["etc/config/openwisp"])
}

func TestGenerateKeepList(t *testing.T) {
	files := map[string]string{
		"etc/config/openwisp":                 "config foo\n",
		"etc/config/system":                   "config foo\n",
		"etc/hotplug.d/openwisp/opensoho":     dumpRadiosScript,
		"etc/hotplug.d/openwisp/opensoho-poe": dumpPoeScript,
		"etc/dropbear/authorized_keys":        "ssh-ed25519 AAAA...\n",
	}

	output := generateKeepList(files)

	// UCI configs are already preserved by OpenWrt's default keep.d rules
	// and must not be listed here.
	assert.NotContains(t, output, "etc/config/")

	// Everything else we push needs to be listed, as an absolute path.
	assert.Contains(t, output, "/etc/hotplug.d/openwisp/opensoho\n")
	assert.Contains(t, output, "/etc/hotplug.d/openwisp/opensoho-poe\n")
	assert.Contains(t, output, "/etc/dropbear/authorized_keys\n")
}

func TestGenerateKeepListOnlyConfigFiles(t *testing.T) {
	files := map[string]string{
		"etc/config/openwisp": "config foo\n",
		"etc/config/system":   "config foo\n",
	}

	// When nothing outside etc/config/ is pushed, there is nothing to
	// keep, so the caller must not add an empty keep.d file to the tar.
	assert.Empty(t, generateKeepList(files))
}

func TestBuildSignalQuality(t *testing.T) {
	clients := []signalClient{
		{-40, "2.4"}, {-50, "5"}, {-60, "5"}, {-70, "5"}, {-78, "2.4"},
		{-79, "2.4"}, {-85, "5"}, {-86, "2.4"}, {-90, "60"},
	}
	overall, bands := buildSignalQuality(clients)

	counts := func(b signalQualityBand) []int {
		out := []int{}
		for _, s := range b.Slices {
			out = append(out, s.Count)
		}
		return out
	}
	assert.Equal(t, []int{2, 2, 1, 2, 2}, counts(overall))

	// 6 GHz has no clients, so only 2.4 and 5 GHz are returned.
	assert.Equal(t, 2, len(bands))
	assert.Equal(t, "2.4", bands[0].Key)
	assert.Equal(t, []int{1, 0, 1, 1, 1}, counts(bands[0]))
	assert.Equal(t, "5", bands[1].Key)
	assert.Equal(t, []int{1, 2, 0, 1, 0}, counts(bands[1]))

	// The filters must select exactly the clients that were counted in the tier.
	assert.Equal(t, "signal >= -50", overall.Slices[0].Filter)
	assert.Equal(t, "signal >= -85 && signal < -78", overall.Slices[3].Filter)
	assert.Equal(t, "signal < -85", overall.Slices[4].Filter)
	assert.Equal(t, `signal >= -70 && signal < -50 && band = "5"`, bands[1].Slices[1].Filter)

	// 6 GHz shows up as soon as it has a client.
	_, bands = buildSignalQuality([]signalClient{{-60, "6"}})
	assert.Equal(t, 3, len(bands))
	assert.Equal(t, "6", bands[2].Key)
}

func TestBuildSignalQualityBins(t *testing.T) {
	clients := []signalClient{
		{-40, "2.4"}, {-50, "5"}, {-60, "5"}, {-70, "5"}, {-78, "2.4"},
		{-79, "2.4"}, {-85, "5"}, {-86, "2.4"}, {-90, "60"},
	}
	overall, bands := buildSignalQuality(clients)

	binCounts := func(b signalQualityBand) []int {
		out := []int{}
		for _, bin := range b.Bins {
			out = append(out, bin.Count)
		}
		return out
	}
	assert.Equal(t, 12, len(overall.Bins))
	assert.Equal(t, []int{2, 1, 2, 0, 1, 0, 1, 0, 1, 0, 1, 0}, binCounts(overall))
	assert.Equal(t, []int{1, 0, 2, 0, 0, 0, 0, 0, 0, 0, 1, 0}, binCounts(bands[0])) // 2.4
	assert.Equal(t, []int{0, 1, 0, 0, 1, 0, 1, 0, 1, 0, 0, 0}, binCounts(bands[1])) // 5

	// The end bins are open-ended so every client is reachable, and the filters
	// select exactly the clients that were counted in that bin.
	assert.Equal(t, "signal < -85", overall.Bins[0].Filter)
	assert.Equal(t, "signal >= -85 && signal < -80", overall.Bins[1].Filter)
	assert.Equal(t, "signal >= -35", overall.Bins[11].Filter)
	assert.Equal(t, `signal >= -85 && signal < -80 && band = "5"`, bands[1].Bins[1].Filter)

	// A client far outside the fixed scale clamps into the nearest end bin.
	outOfRange, _ := buildSignalQuality([]signalClient{{-150, "2.4"}, {-10, "2.4"}})
	assert.Equal(t, 1, outOfRange.Bins[0].Count)
	assert.Equal(t, 1, outOfRange.Bins[11].Count)
}

func TestDeviceDeleteError(t *testing.T) {
	// Still referenced: the collection is named
	referenced := router.NewBadRequestError("Failed to delete record.", errors.New("the record cannot be deleted because it is part of a required reference in record l6bh6eqwcptgxzh (client_steering collection)"))
	err := deviceDeleteError("OpenWrt-Garage", referenced)
	assert.Equal(t, `Cannot delete device "OpenWrt-Garage" because it is still used in the "client_steering" collection.`, err.Error())

	// Regexp doesn't match: the original error is returned
	other := router.NewBadRequestError("Failed to delete record.", errors.New("database is locked"))
	assert.Same(t, other, deviceDeleteError("OpenWrt-Garage", other))

	// No raw error or not an ApiError: returned as is
	noRaw := router.NewBadRequestError("Failed to delete record.", nil)
	assert.Same(t, noRaw, deviceDeleteError("OpenWrt-Garage", noRaw))
	plain := errors.New("plain")
	assert.Same(t, plain, deviceDeleteError("OpenWrt-Garage", plain))
	assert.Nil(t, deviceDeleteError("OpenWrt-Garage", nil))
}

func TestFtPskGenerateLocal(t *testing.T) {
	tests := map[string]int{
		"psk":           1,
		"psk2":          1,
		"psk2+ccmp":     1,
		"psk-mixed+aes": 1,
		"sae":           0,
		"sae+ccmp":      0,
		"sae-mixed":     0,
		"sae-compat":    0,
		"psk3":          0,
		"owe":           0,
		"none":          0,
		"":              0,
	}
	for encryption, want := range tests {
		t.Run(encryption, func(t *testing.T) {
			assert.Equal(t, want, ftPskGenerateLocal(encryption))
		})
	}
}

func TestNormalizeClientMAC(t *testing.T) {
	tests := map[string]string{
		"c4:9E:7E:17:e6:20":   "c4:9e:7e:17:e6:20",
		"C4:9E:7E:17:E6:20":   "c4:9e:7e:17:e6:20",
		" c4:9e:7e:17:e6:20 ": "c4:9e:7e:17:e6:20",
		"C4-9E-7E-17-E6-20":   "c4:9e:7e:17:e6:20",
		"NOT-A-MAC":           "not-a-mac",
	}
	for in, want := range tests {
		assert.Equal(t, want, normalizeClientMAC(in), "input %q", in)
	}
}
