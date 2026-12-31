package deej

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"go.uber.org/zap"
)

type fakeSession struct {
	key    string
	volume float32
}

func (s *fakeSession) GetVolume() float32        { return s.volume }
func (s *fakeSession) SetVolume(v float32) error { s.volume = v; return nil }
func (s *fakeSession) Key() string               { return s.key }
func (s *fakeSession) Release()                  {}

func TestMasterVolumeRangeAppliesToMasterOnly(t *testing.T) {
	mapping := newSliderMap()
	mapping.set(0, []string{masterSessionName, "game"})

	master, game := &fakeSession{key: masterSessionName}, &fakeSession{key: "game"}
	m := &sessionMap{
		deej: &Deej{config: &CanonicalConfig{
			SliderMapping:     mapping,
			MasterVolumeRange: volumeRange{Min: 10, Max: 50},
		}},
		logger:             zap.NewNop().Sugar(),
		m:                  map[string][]Session{},
		lock:               &sync.Mutex{},
		lastSessionRefresh: time.Now(),
	}
	m.add(master)
	m.add(game)

	for slider, want := range map[float32]float32{0: 0.1, 0.5: 0.3, 1: 0.5} {
		m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 0, PercentValue: slider})

		if math.Abs(float64(master.volume-want)) > 0.0001 || game.volume != slider {
			t.Errorf("slider %v: master %v (want %v), game %v", slider, master.volume, want, game.volume)
		}
	}
}

func TestMasterRangeEndpoint(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("com_port: COM4\n"), 0644); err != nil {
		t.Fatal(err)
	}

	user := viper.New()
	user.SetConfigFile(file)
	if err := user.ReadInConfig(); err != nil {
		t.Fatal(err)
	}

	s := &ledServer{
		logger: zap.NewNop().Sugar(),
		token:  "t",
		deej:   &Deej{config: &CanonicalConfig{userConfig: user}, sessions: &sessionMap{}},
	}

	for body, want := range map[string]int{
		`{"min":0,"max":40}`:   http.StatusOK,
		`{"min":50,"max":50}`:  http.StatusBadRequest,
		`{"min":0,"max":101}`:  http.StatusBadRequest,
		`{"min":-1,"max":100}`: http.StatusBadRequest,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/master-range", strings.NewReader(body))
		req.Header.Set(ledTokenHeader, "t")
		res := httptest.NewRecorder()
		s.handleMasterRange(res, req)

		if res.Code != want {
			t.Errorf("%s: got %d, want %d", body, res.Code, want)
		}
	}

	saved, _ := os.ReadFile(file)
	if !strings.Contains(string(saved), "master_volume_max: 40") || !strings.Contains(string(saved), "com_port: COM4") {
		t.Errorf("unexpected config:\n%s", saved)
	}
}
