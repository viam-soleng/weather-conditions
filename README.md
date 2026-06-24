# weather-conditions

A Viam module that reports **current weather conditions at the machine's
present position**. Position is read from any **movement sensor** component
that supports `Position()` (e.g. the
[`viam-SY50-sonarapi`](../viam-SY50-sonarapi) `ownship-gps`, or a plain
GPS); conditions are decoded from NOAA's GFS 0.25° global model, fetched as
GRIB2 from [NOMADS](https://nomads.ncep.noaa.gov/).

The GRIB2 decoder is lifted from `github.com/erh/viam-chartplotter`'s
weather package (simple + complex packing, regular lat/lon grids) and uses
a similar descriptive `User-Agent` string to identity the module to the public
weather services.

## Model `viam-soleng:weather-conditions:noaa`

A `rdk:component:sensor`. Each `Readings()` call:

1. reads the machine latitude/longitude from the configured movement sensor,
2. fetches the latest published GFS analysis (`f000`) for a small subregion
   around that point (walking back a cycle if the freshest run isn't on
   NOMADS yet),
3. decodes the GRIB2 messages, samples the nearest grid cell, and returns
   the conditions.

NOMADS fetches are throttled to `refresh_interval_sec`; between fetches the
last successful readings are returned, so high-rate data capture won't
hammer the upstream.

### Configuration

```json
{
  "movement_sensor_component": "sy50-gps",
  "refresh_interval_sec": 600,
  "timeout_sec": 120
}
```

| Attribute                   | Type   | Required | Default | Description                                                          |
| --------------------------- | ------ | -------- | ------- | -------------------------------------------------------------------- |
| `movement_sensor_component` | string | yes      | —       | Name of a movement sensor component whose `Position()` returns lat/lon. |
| `refresh_interval_sec`      | int    | no       | 600     | Minimum seconds between NOMADS fetches.                              |
| `timeout_sec`               | int    | no       | 120     | HTTP timeout for NOMADS requests.                                   |

The `movement_sensor_component` dependency can be any `rdk:component:movement_sensor`
that supports position — for example the
`kongsberg:viam-SY50-sonarapi:ownship-gps` model, or a standard GPS.

### Readings output

Numeric fields are omitted if the parameter is absent from the analysis.

```json
{
  "source": "noaa-gfs-0p25",
  "requested_lat": 41.3,
  "requested_lon": -72.1,
  "grid_lat": 41.25,
  "grid_lon": -72,
  "cycle": "2026-06-24T00:00:00Z",
  "valid_time": "2026-06-24T00:00:00Z",
  "forecast_hour": 0,
  "temperature_c": 19.63,
  "temperature_f": 67.34,
  "relative_humidity_pct": 90.6,
  "wind_speed_kt": 4.0,
  "wind_speed_ms": 2.06,
  "wind_direction_deg": 12.5,
  "wind_gust_kt": 8.18,
  "wind_gust_ms": 4.21,
  "pressure_hpa": 1011.2
}
```

`wind_direction_deg` is the meteorological direction the wind blows *from*.

### DoCommand

For diagnostics, `DoCommand` accepts an explicit position and returns the
conditions there without touching the movement sensor:

```json
{ "latitude": 40.933, "longitude": -72.577 }
```

Any other command returns the live readings (forcing a fresh fetch).

## CLI

A standalone diagnostic tool (no robot required):

```bash
go run ./cmd/cli -lat 40.933 -lon -72.577
```

## Build

`make module.tar.gz` cross-compiles a tarball for every supported
architecture (must match `meta.json` `build.arch`):

- `linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`

Each lands at `bin/<os>-<arch>/module.tar.gz` containing
`bin/weather-conditions[.exe]` and `meta.json`. A single host build is just
`make bin/weather-conditions`.

`make upload VERSION=x.y.z` prints the `viam module upload` command per
platform.
