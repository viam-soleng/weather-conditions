// Command cli is a diagnostic tool that fetches current NOAA GFS conditions
// for a latitude/longitude without a running robot.
//
//	go run ./cmd/cli -lat 41.3 -lon -72.1
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	weatherconditions "weather-conditions"

	"go.viam.com/rdk/logging"
)

func main() {
	lat := flag.Float64("lat", 0, "latitude (degrees, -90..90)")
	lon := flag.Float64("lon", 0, "longitude (degrees, -180..180)")
	flag.Parse()

	logger := logging.NewLogger("weather-conditions-cli")
	client := &http.Client{Timeout: 120 * time.Second}

	conds, err := weatherconditions.FetchConditionsAt(context.Background(), client, *lat, *lon, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(conds, "", "  ")
	fmt.Println(string(out))
}
