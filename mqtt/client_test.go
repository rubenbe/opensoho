package mqtt

import (
	"sync"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/rubenbe/opensoho/poe"
	"github.com/stretchr/testify/assert"
)

type fakeToken struct{}

func (fakeToken) Wait() bool                     { return true }
func (fakeToken) WaitTimeout(time.Duration) bool { return true }
func (fakeToken) Done() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}
func (fakeToken) Error() error { return nil }

type message struct {
	Topic    string
	QoS      byte
	Retained bool
	Payload  string
}

// fakeClient records publishes. Methods not overridden panic via the nil
// embedded interface, which flags unexpected client usage.
type fakeClient struct {
	paho.Client

	mu           sync.Mutex
	connected    bool
	messages     []message
	disconnected bool
}

func (f *fakeClient) IsConnected() bool { return f.connected }

func (f *fakeClient) Publish(topic string, qos byte, retained bool, payload interface{}) paho.Token {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s string
	switch v := payload.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	}
	f.messages = append(f.messages, message{topic, qos, retained, s})
	return fakeToken{}
}

func (f *fakeClient) Disconnect(uint) { f.disconnected = true }

func (f *fakeClient) topics() []string {
	var t []string
	for _, m := range f.messages {
		t = append(t, m.Topic)
	}
	return t
}

func (f *fakeClient) reset() { f.messages = nil }

func newTestPublisher(connected bool) (*Publisher, *fakeClient) {
	fc := &fakeClient{connected: connected}
	return &Publisher{client: fc, published: map[string]bool{}}, fc
}

func testDevice(id, name string) *core.Record {
	r := core.NewRecord(core.NewBaseCollection("devices"))
	r.Id = id
	r.Set("name", name)
	return r
}

func testInfo() poe.Info {
	return poe.Info{Ports: map[string]poe.RawPort{
		"lan2": {Consumption: 3.5},
		"lan1": {Consumption: 6.4},
	}}
}

func TestPublishPoE(t *testing.T) {
	p, fc := newTestPublisher(true)
	p.PublishPoE(testDevice("dev1", "switch"), testInfo())

	assert.Equal(t, []message{
		{"homeassistant/sensor/opensoho_dev1/lan1/config", 1, true, fc.messages[0].Payload},
		{"opensoho/dev1/poe/lan1", 0, false, "6.4"},
		{"homeassistant/sensor/opensoho_dev1/lan2/config", 1, true, fc.messages[2].Payload},
		{"opensoho/dev1/poe/lan2", 0, false, "3.5"},
		{"opensoho/dev1/status", 1, true, payloadOnline},
	}, fc.messages)
	assert.Contains(t, fc.messages[0].Payload, `"unique_id":"opensoho_dev1_poe_lan1"`)
	assert.Contains(t, fc.messages[2].Payload, `"unique_id":"opensoho_dev1_poe_lan2"`)
}

func TestPublishPoEDiscoveryOnlyOnce(t *testing.T) {
	p, fc := newTestPublisher(true)
	dev := testDevice("dev1", "switch")
	p.PublishPoE(dev, testInfo())
	fc.reset()

	p.PublishPoE(dev, testInfo())
	assert.Equal(t, []string{
		"opensoho/dev1/poe/lan1",
		"opensoho/dev1/poe/lan2",
		"opensoho/dev1/status",
	}, fc.topics(), "Discovery configs must not be republished on the same connection")
}

func TestPublishPoEDiscoveryPerDevice(t *testing.T) {
	p, fc := newTestPublisher(true)
	info := poe.Info{Ports: map[string]poe.RawPort{"lan1": {}}}
	p.PublishPoE(testDevice("dev1", ""), info)
	p.PublishPoE(testDevice("dev2", ""), info)
	assert.Contains(t, fc.topics(), "homeassistant/sensor/opensoho_dev1/lan1/config")
	assert.Contains(t, fc.topics(), "homeassistant/sensor/opensoho_dev2/lan1/config")
}

func TestPublishPoENoPorts(t *testing.T) {
	p, fc := newTestPublisher(true)
	p.PublishPoE(testDevice("dev1", "switch"), poe.Info{})
	assert.Equal(t, []string{"opensoho/dev1/status"}, fc.topics())
}

func TestOnConnectResetsDiscoveryCache(t *testing.T) {
	p, fc := newTestPublisher(true)
	dev := testDevice("dev1", "switch")
	p.PublishPoE(dev, testInfo())
	fc.reset()

	p.onConnect(fc)
	assert.Equal(t, []message{{serviceStatusTopic, 1, true, payloadOnline}}, fc.messages)
	fc.reset()

	p.PublishPoE(dev, testInfo())
	assert.Contains(t, fc.topics(), "homeassistant/sensor/opensoho_dev1/lan1/config",
		"Discovery configs must be republished after a reconnect")
}

func TestDisconnectedPublisherIsNoop(t *testing.T) {
	p, fc := newTestPublisher(false)
	p.PublishPoE(testDevice("dev1", "switch"), testInfo())
	p.PublishDeviceOffline("dev1")
	assert.Empty(t, fc.messages)
	assert.Empty(t, p.published, "Discovery cache must stay untouched while offline")
}

func TestPublishDeviceOffline(t *testing.T) {
	p, fc := newTestPublisher(true)
	p.PublishDeviceOffline("dev1")
	assert.Equal(t, []message{{"opensoho/dev1/status", 1, true, payloadOffline}}, fc.messages)
}

func TestCloseConnected(t *testing.T) {
	p, fc := newTestPublisher(true)
	p.Close()
	assert.Equal(t, []message{{serviceStatusTopic, 1, true, payloadOffline}}, fc.messages)
	assert.True(t, fc.disconnected)
}

func TestCloseDisconnected(t *testing.T) {
	p, fc := newTestPublisher(false)
	p.Close()
	assert.Empty(t, fc.messages)
	assert.True(t, fc.disconnected)
}

// setCurrent swaps the package singleton for the duration of a test.
func setCurrent(t *testing.T, p *Publisher) {
	mu.Lock()
	old := current
	current = p
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		current = old
		mu.Unlock()
	})
}

func TestPackageLevelFunctions(t *testing.T) {
	p, fc := newTestPublisher(true)
	setCurrent(t, p)

	PublishPoE(testDevice("dev1", "switch"), poe.Info{})
	PublishDeviceOffline("dev2")
	assert.Equal(t, []string{"opensoho/dev1/status", "opensoho/dev2/status"}, fc.topics())

	fc.reset()
	Close()
	assert.True(t, fc.disconnected)
	assert.Nil(t, get())
}

func TestConfigureDisabledTearsDown(t *testing.T) {
	for name, cfg := range map[string]Config{
		"disabled":     {Enabled: false, Broker: "tcp://127.0.0.1:1"},
		"empty broker": {Enabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			p, fc := newTestPublisher(true)
			setCurrent(t, p)

			assert.NoError(t, Configure(cfg))
			assert.Nil(t, get())
			assert.True(t, fc.disconnected, "The previous publisher must be closed")
			assert.Equal(t, []string{serviceStatusTopic}, fc.topics())
		})
	}
}

func TestConfigureConnectFailureKeepsPublisher(t *testing.T) {
	setCurrent(t, nil)

	// Nothing listens on port 1, so the connect is refused immediately.
	err := Configure(Config{Enabled: true, Broker: "tcp://127.0.0.1:1", Username: "u", Password: "p"})
	assert.Error(t, err)
	p := get()
	if assert.NotNil(t, p, "Publisher is kept so auto-reconnect can recover") {
		r := p.client.OptionsReader()
		assert.Equal(t, "u", r.Username())
		assert.Equal(t, "p", r.Password())
		assert.True(t, r.AutoReconnect())
		assert.Equal(t, serviceStatusTopic, r.WillTopic())
		assert.Equal(t, []byte(payloadOffline), r.WillPayload())
		assert.True(t, r.WillRetained())
	}
	Close()
	assert.Nil(t, get())
}
