// Package weatherconditions implements a Viam sensor that reports current
// weather conditions (wind, temperature, pressure, humidity, gust) at the
// machine's present position.
//
// Position comes from any movement sensor that supports Position() (e.g.
// the viam-SY50-sonarapi ownship-gps, or a plain GPS); the conditions come
// from NOAA's GFS 0.25° analysis, decoded from GRIB2.
package weatherconditions

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
)

// Model is the resource model triple for this sensor.
var Model = resource.NewModel("viam-soleng", "weather-conditions", "noaa")

func init() {
	resource.RegisterComponent(sensor.API, Model,
		resource.Registration[sensor.Sensor, *Config]{
			Constructor: newWeatherConditions,
		},
	)
}

// Config is the model's configuration.
type Config struct {
	// MovementSensor is the name of the movement sensor component that
	// supplies the machine position. Any movement sensor whose Position()
	// returns a lat/lon point works (e.g. the viam-SY50-sonarapi
	// ownship-gps, or a plain GPS).
	MovementSensor string `json:"movement_sensor_component"`
	// RefreshIntervalSec throttles how often we hit NOMADS. Between
	// refreshes Readings returns the last successful result. Default 600.
	RefreshIntervalSec int `json:"refresh_interval_sec,omitempty"`
	// TimeoutSec is the HTTP timeout for NOMADS requests. Default 120.
	TimeoutSec int `json:"timeout_sec,omitempty"`
}

// Validate checks the config and declares the movement sensor as a required
// dependency so the robot wires it up before constructing us.
func (cfg *Config) Validate(path string) ([]string, []string, error) {
	if cfg.MovementSensor == "" {
		return nil, nil, fmt.Errorf("movement_sensor_component is required (name of a movement sensor that returns Position)")
	}
	return []string{cfg.MovementSensor}, nil, nil
}

type weatherConditions struct {
	resource.AlwaysRebuild
	resource.Named

	name   resource.Name
	logger logging.Logger
	cfg    *Config

	posSensor movementsensor.MovementSensor
	client    *http.Client
	refresh   time.Duration

	cancelCtx  context.Context
	cancelFunc func()

	mu        sync.Mutex
	lastAt    time.Time
	lastReads map[string]interface{}
}

func newWeatherConditions(ctx context.Context, deps resource.Dependencies, rawConf resource.Config, logger logging.Logger) (sensor.Sensor, error) {
	conf, err := resource.NativeConfig[*Config](rawConf)
	if err != nil {
		return nil, err
	}

	posSensor, err := movementsensor.FromProvider(deps, conf.MovementSensor)
	if err != nil {
		return nil, fmt.Errorf("movement_sensor_component %q: %w", conf.MovementSensor, err)
	}

	timeout := 120 * time.Second
	if conf.TimeoutSec > 0 {
		timeout = time.Duration(conf.TimeoutSec) * time.Second
	}
	refresh := 600 * time.Second
	if conf.RefreshIntervalSec > 0 {
		refresh = time.Duration(conf.RefreshIntervalSec) * time.Second
	}

	cancelCtx, cancelFunc := context.WithCancel(context.Background())
	return &weatherConditions{
		Named:      rawConf.ResourceName().AsNamed(),
		name:       rawConf.ResourceName(),
		logger:     logger,
		cfg:        conf,
		posSensor:  posSensor,
		client:     &http.Client{Timeout: timeout},
		refresh:    refresh,
		cancelCtx:  cancelCtx,
		cancelFunc: cancelFunc,
	}, nil
}

func (s *weatherConditions) Name() resource.Name {
	return s.name
}

// Readings reads the machine position from the movement sensor dependency,
// fetches the current GFS conditions for that position, and returns them.
// NOMADS fetches are throttled to refresh interval; between fetches the
// last successful readings are returned.
func (s *weatherConditions) Readings(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	force, _ := extra["force"].(bool)
	if !force && s.lastReads != nil && time.Since(s.lastAt) < s.refresh {
		return s.lastReads, nil
	}

	lat, lon, err := s.readPosition(ctx)
	if err != nil {
		if s.lastReads != nil {
			s.logger.Warnf("position read failed, returning cached conditions: %v", err)
			return s.lastReads, nil
		}
		return nil, err
	}

	cond, err := fetchGFSConditions(ctx, s.client, lat, lon, s.logger)
	if err != nil {
		if s.lastReads != nil {
			s.logger.Warnf("GFS fetch failed, returning cached conditions: %v", err)
			return s.lastReads, nil
		}
		return nil, err
	}

	reads := conditionsToReadings(cond, lat, lon)
	s.lastReads = reads
	s.lastAt = time.Now()
	return reads, nil
}

// readPosition reads the machine latitude/longitude from the movement
// sensor dependency's Position().
func (s *weatherConditions) readPosition(ctx context.Context) (lat, lon float64, err error) {
	pt, _, err := s.posSensor.Position(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("read movement sensor position: %w", err)
	}
	if pt == nil {
		return 0, 0, fmt.Errorf("movement sensor returned nil position")
	}
	return pt.Lat(), pt.Lng(), nil
}

// DoCommand supports an explicit position query for testing/diagnostics:
//
//	{"latitude": <deg>, "longitude": <deg>}
//
// returns the conditions at those coordinates without touching the movement
// sensor. Any other command returns the live readings (equivalent to
// Readings with {"force": true}).
func (s *weatherConditions) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	lat, latOK := toFloat(cmd["latitude"])
	lon, lonOK := toFloat(cmd["longitude"])
	if latOK && lonOK {
		cond, err := fetchGFSConditions(ctx, s.client, lat, lon, s.logger)
		if err != nil {
			return nil, err
		}
		return conditionsToReadings(cond, lat, lon), nil
	}
	return s.Readings(ctx, map[string]interface{}{"force": true})
}

func (s *weatherConditions) Close(context.Context) error {
	s.cancelFunc()
	return nil
}

// conditionsToReadings flattens decoded conditions into the readings map.
// Only the parameters actually present in the analysis are included.
func conditionsToReadings(c *gfsConditions, reqLat, reqLon float64) map[string]interface{} {
	m := map[string]interface{}{
		"source":        "noaa-gfs-0p25",
		"requested_lat": reqLat,
		"requested_lon": reqLon,
		"grid_lat":      c.GridLat,
		"grid_lon":      c.GridLon,
		"cycle":         c.Cycle.Format(time.RFC3339),
		"valid_time":    c.ValidTime.Format(time.RFC3339),
		"forecast_hour": c.ForecastHour,
	}
	putF(m, "temperature_c", c.TempC)
	putF(m, "temperature_f", c.TempF)
	putF(m, "wind_speed_kt", c.WindSpeedKt)
	putF(m, "wind_speed_ms", c.WindSpeedMs)
	putF(m, "wind_direction_deg", c.WindDirDeg)
	putF(m, "wind_gust_kt", c.WindGustKt)
	putF(m, "wind_gust_ms", c.WindGustMs)
	putF(m, "pressure_hpa", c.PressureHpa)
	putF(m, "relative_humidity_pct", c.RelHumidityPct)
	return m
}

func putF(m map[string]interface{}, key string, v *float64) {
	if v != nil {
		m[key] = *v
	}
}

// toFloat coerces a JSON-decoded number (which may arrive as float64, int,
// or json.Number) to float64.
func toFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}
