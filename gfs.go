package weatherconditions

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"go.viam.com/rdk/logging"
)

// userAgent identifies us to NOAA NOMADS. Similar to the
// User-Agent that viam-chartplotter sends to ECMWF Open Data
// (ecmwfUserAgent in weather/weather_models.go) — the default Go
// "Go-http-client/1.1" UA trips rate-limit / WAF rules on these public
// weather endpoints, so we send a UA with a contact URL instead.
const userAgent = "viam-weather-conditions/0.1 (+https://github.com/viam-soleng/weather-conditions)"

// NOMADS GFS 0.25° filter endpoint. The filter lets us subset by variable,
// level, and geographic subregion so we pull a few-kilobyte slice around
// the machine instead of the full ~500 MB global GRIB2.
//
// Substitution order: cycle hour (file), cycle hour (file), then the five
// subregion bounds, then the YYYYMMDD date and cycle hour (dir). The %% in
// the dir path are literal % so the /-escapes (%2F) survive Sprintf.
const nomadsGFSURLTemplate = "https://nomads.ncep.noaa.gov/cgi-bin/filter_gfs_0p25.pl" +
	"?file=gfs.t%02dz.pgrb2.0p25.f000" +
	"&lev_2_m_above_ground=on" +
	"&lev_10_m_above_ground=on" +
	"&lev_mean_sea_level=on" +
	"&lev_surface=on" +
	"&var_TMP=on&var_RH=on&var_UGRD=on&var_VGRD=on&var_PRMSL=on&var_GUST=on" +
	"&subregion=&leftlon=%.3f&rightlon=%.3f&toplat=%.3f&bottomlat=%.3f" +
	"&dir=%%2Fgfs.%s%%2F%02d%%2Fatmos"

const (
	// GFS 0.25° runs (00/06/12/18 UTC) land on NOMADS ~3.5 h after the
	// cycle hour; back off 4 h before assuming a cycle is published.
	gfsPublishLagHours = 4
	// How far back to walk if the freshest cycle isn't on NOMADS yet.
	gfsMaxCycleWalkBack = 4
	// Half-width of the subregion box (degrees). 0.75° at a 0.25° grid
	// guarantees we capture the ring of cells around the point even right
	// on a grid line.
	gfsSubregionPad = 0.75
	// Values at/above this are GFS "missing" sentinels (~9.999e20).
	gfsMissingThreshold = 1e19
)

// GRIB2 parameter identities (discipline 0 = meteorological products
// unless noted). See WMO GRIB2 Code Tables 4.1/4.2 and 4.5.
const (
	surfGroundOrWater  = 1   // Table 4.5: ground or water surface
	surfMeanSeaLevel   = 101 // mean sea level
	surfHeightAboveGnd = 103 // specified height above ground (m)
	catTemperature     = 0
	paramTMP           = 0
	catMoisture        = 1
	paramRH            = 1
	catMomentum        = 2
	paramUGRD          = 2
	paramVGRD          = 3
	paramGUST          = 22
	catMass            = 3
	paramPRMSL         = 1
)

// gfsConditions is the decoded set of surface conditions at the nearest
// GFS grid cell to the requested position. Optional fields are pointers so
// a parameter missing from the analysis is simply omitted rather than
// reported as a bogus zero.
type gfsConditions struct {
	Cycle        time.Time
	ValidTime    time.Time
	ForecastHour int
	GridLat      float64
	GridLon      float64

	TempC *float64
	TempF *float64

	WindSpeedKt *float64
	WindSpeedMs *float64
	WindDirDeg  *float64

	WindGustKt *float64
	WindGustMs *float64

	PressureHpa    *float64
	RelHumidityPct *float64
}

// FetchConditionsAt fetches the current GFS conditions at (lat, lon) and
// returns them as the same readings map the sensor produces. Exposed for
// the cmd/cli diagnostic tool.
func FetchConditionsAt(ctx context.Context, client *http.Client, lat, lon float64, logger logging.Logger) (map[string]any, error) {
	cond, err := fetchGFSConditions(ctx, client, lat, lon, logger)
	if err != nil {
		return nil, err
	}
	return conditionsToReadings(cond, lat, lon), nil
}

// fetchGFSConditions resolves the latest available GFS cycle, downloads the
// f000 (analysis) subregion GRIB2 around (lat, lon), decodes it, and samples
// the nearest grid cell.
func fetchGFSConditions(ctx context.Context, client *http.Client, lat, lon float64, logger logging.Logger) (*gfsConditions, error) {
	if lat < -90 || lat > 90 {
		return nil, fmt.Errorf("latitude %.4f out of range", lat)
	}
	// GFS grids are 0..360 in longitude; normalise so the subregion bounds
	// and the sampler agree.
	gridLon := math.Mod(lon, 360)
	if gridLon < 0 {
		gridLon += 360
	}

	cycle := latestLikelyCycle(time.Now().UTC())
	var lastErr error
	for attempt := 0; attempt <= gfsMaxCycleWalkBack; attempt++ {
		grib, err := fetchGFSSubregion(ctx, client, cycle, gridLon, lat, logger)
		if err != nil {
			lastErr = err
			logger.Debugf("gfs: cycle %s not usable: %v (walking back)", cycle.Format("2006-01-02T15Z"), err)
			cycle = cycle.Add(-6 * time.Hour)
			continue
		}
		cond, err := decodeConditions(grib, cycle, gridLon, lat)
		if err != nil {
			return nil, fmt.Errorf("decode GFS %s: %w", cycle.Format("2006-01-02T15Z"), err)
		}
		return cond, nil
	}
	return nil, fmt.Errorf("no usable GFS cycle in last %d tries: %w", gfsMaxCycleWalkBack+1, lastErr)
}

// latestLikelyCycle returns the most recent 00/06/12/18 UTC cycle that
// should already be published given the publish lag.
func latestLikelyCycle(now time.Time) time.Time {
	t := now.Add(-gfsPublishLagHours * time.Hour)
	cycleHour := (t.Hour() / 6) * 6
	return time.Date(t.Year(), t.Month(), t.Day(), cycleHour, 0, 0, 0, time.UTC)
}

// fetchGFSSubregion downloads the NOMADS subregion GRIB2 for one cycle. It
// returns an error (so the caller walks back a cycle) when the response
// isn't a GRIB2 payload — NOMADS answers 200 with a short HTML/text body
// when a requested cycle isn't on disk yet.
func fetchGFSSubregion(ctx context.Context, client *http.Client, cycle time.Time, gridLon, lat float64, logger logging.Logger) ([]byte, error) {
	cc := cycle.Hour()
	date := cycle.Format("20060102")
	left := gridLon - gfsSubregionPad
	right := gridLon + gfsSubregionPad
	top := math.Min(90, lat+gfsSubregionPad)
	bottom := math.Max(-90, lat-gfsSubregionPad)

	url := fmt.Sprintf(nomadsGFSURLTemplate, cc, left, right, top, bottom, date, cc)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nomads %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	logger.Debugf("gfs: GET cycle=%s dur=%s status=%d bytes=%d", cycle.Format("2006-01-02T15Z"), time.Since(start), resp.StatusCode, len(body))
	if len(body) < 4 || string(body[:4]) != "GRIB" {
		return nil, fmt.Errorf("not a GRIB2 payload (%d bytes)", len(body))
	}
	return body, nil
}

// decodeConditions walks every message in the subregion GRIB2, samples the
// nearest grid cell to (gridLon, lat) for each parameter we recognise, and
// assembles the conditions struct.
func decodeConditions(grib []byte, cycle time.Time, gridLon, lat float64) (*gfsConditions, error) {
	want := func(discipline, paramCat, paramNum, surfType int, surfValue float64) bool {
		if discipline != 0 {
			return false
		}
		switch {
		case paramCat == catTemperature && paramNum == paramTMP && surfType == surfHeightAboveGnd && surfValue == 2:
			return true
		case paramCat == catMoisture && paramNum == paramRH && surfType == surfHeightAboveGnd && surfValue == 2:
			return true
		case paramCat == catMomentum && paramNum == paramUGRD && surfType == surfHeightAboveGnd && surfValue == 10:
			return true
		case paramCat == catMomentum && paramNum == paramVGRD && surfType == surfHeightAboveGnd && surfValue == 10:
			return true
		case paramCat == catMomentum && paramNum == paramGUST && surfType == surfGroundOrWater:
			return true
		case paramCat == catMass && paramNum == paramPRMSL && surfType == surfMeanSeaLevel:
			return true
		}
		return false
	}

	// f000 is the analysis: valid time == cycle time, the most "current"
	// snapshot GFS publishes.
	const forecastHour = 0
	cond := &gfsConditions{
		Cycle:        cycle,
		ValidTime:    cycle,
		ForecastHour: forecastHour,
	}
	var uVal, vVal *float64

	for off := 0; off < len(grib); {
		end, rec, err := parseGRIBMessage(grib[off:], forecastHour, want)
		if err != nil {
			return nil, fmt.Errorf("message @ off=%d: %w", off, err)
		}
		if rec != nil {
			v, gLat, gLon, ok := sampleNearest(rec, gridLon, lat)
			if ok {
				cond.GridLat = gLat
				cond.GridLon = gLon
				h := rec.Header
				// First message of each kind wins (defensive against any
				// duplicate messages in the subset).
				switch {
				case h.ParameterCategory == catTemperature && h.ParameterNumber == paramTMP && cond.TempC == nil:
					c := v - 273.15
					f := c*9/5 + 32
					cond.TempC, cond.TempF = &c, &f
				case h.ParameterCategory == catMoisture && h.ParameterNumber == paramRH && cond.RelHumidityPct == nil:
					rh := v
					cond.RelHumidityPct = &rh
				case h.ParameterCategory == catMomentum && h.ParameterNumber == paramUGRD && uVal == nil:
					u := v
					uVal = &u
				case h.ParameterCategory == catMomentum && h.ParameterNumber == paramVGRD && vVal == nil:
					vv := v
					vVal = &vv
				case h.ParameterCategory == catMomentum && h.ParameterNumber == paramGUST && cond.WindGustMs == nil:
					ms := v
					kt := ms * 1.9438445
					cond.WindGustMs, cond.WindGustKt = &ms, &kt
				case h.ParameterCategory == catMass && h.ParameterNumber == paramPRMSL && cond.PressureHpa == nil:
					hpa := v / 100
					cond.PressureHpa = &hpa
				}
			}
		}
		if end <= 0 {
			break
		}
		off += end
	}

	if uVal != nil && vVal != nil {
		ms := math.Hypot(*uVal, *vVal)
		kt := ms * 1.9438445
		// Meteorological convention: direction the wind blows *from*.
		dir := math.Mod(math.Atan2(-*uVal, -*vVal)*180/math.Pi+360, 360)
		cond.WindSpeedMs, cond.WindSpeedKt, cond.WindDirDeg = &ms, &kt, &dir
	}

	return cond, nil
}

// sampleNearest finds the grid cell closest to (targetLon, targetLat) in a
// regular lat/lon GRIB record and returns its value plus the cell's actual
// coordinates. ok is false when the cell holds a GFS missing-value
// sentinel. The record is small (a subregion box), so a full scan is cheap
// and sidesteps scan-mode edge cases.
func sampleNearest(rec *gribRecord, targetLon, targetLat float64) (val, cellLat, cellLon float64, ok bool) {
	h := rec.Header
	if h.Nx <= 0 || h.Ny <= 0 || len(rec.Data) < h.Nx*h.Ny {
		return 0, 0, 0, false
	}
	dx := math.Abs(h.Dx)
	dy := math.Abs(h.Dy)
	// Scan-mode bits (Table 3.4): 0x80 → i scans E→W, 0x40 → j scans S→N.
	iNeg := h.ScanMode&0x80 != 0
	jPos := h.ScanMode&0x40 != 0

	cosLat := math.Cos(targetLat * math.Pi / 180)
	best := math.MaxFloat64
	bestIdx := -1
	var bLat, bLon float64
	for row := 0; row < h.Ny; row++ {
		lat := h.La1 - float64(row)*dy
		if jPos {
			lat = h.La1 + float64(row)*dy
		}
		for col := 0; col < h.Nx; col++ {
			lon := h.Lo1 + float64(col)*dx
			if iNeg {
				lon = h.Lo1 - float64(col)*dx
			}
			dLat := lat - targetLat
			dLon := (lon - targetLon) * cosLat
			d := dLat*dLat + dLon*dLon
			if d < best {
				best = d
				bestIdx = row*h.Nx + col
				bLat, bLon = lat, lon
			}
		}
	}
	if bestIdx < 0 || bestIdx >= len(rec.Data) {
		return 0, 0, 0, false
	}
	v := rec.Data[bestIdx]
	if math.IsNaN(v) || math.Abs(v) >= gfsMissingThreshold {
		return 0, 0, 0, false
	}
	// Report cell longitude in -180..180 for human readability.
	if bLon > 180 {
		bLon -= 360
	}
	return v, bLat, bLon, true
}
