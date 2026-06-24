package main

import (
	weatherconditions "weather-conditions"

	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/module"
	"go.viam.com/rdk/resource"
)

func main() {
	module.ModularMain(resource.APIModel{API: sensor.API, Model: weatherconditions.Model})
}
