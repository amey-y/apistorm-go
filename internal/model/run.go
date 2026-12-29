package model

import "encoding/json"

type Stage struct {
	DurationSec float64 `json:"durationSec"`
	TPS         float64 `json:"tps"`
}

type Threshold struct {
	Metric string  `json:"metric"` // p50..p99 avg max errorRate checkRate rps cbP95 cbTimeoutRate deliveredRate
	Op     string  `json:"op"`
	Value  float64 `json:"value"`
}

type RunData struct {
	Rows []map[string]any `json:"rows"`
	Mode string           `json:"mode"` // sequential or random
	// Generator makes the rows on the way, for any number of phone numbers. It is a definition of the number generator.
	Generator json.RawMessage `json:"generator,omitempty"`
}

// RunConfig describes a load test. The field names are those of the Node version.
type RunConfig struct {
	Name                string      `json:"name"`
	Mode                string      `json:"mode"` // rate: fixed TPS; vus: virtual users
	TPS                 float64     `json:"tps"`
	StartTPS            float64     `json:"startTps"`
	DurationSec         float64     `json:"durationSec"`
	RampUpSec           float64     `json:"rampUpSec"`
	UseStages           bool        `json:"useStages"`
	Stages              []Stage     `json:"stages"`
	VUs                 int         `json:"vus"`
	Iterations          int64       `json:"iterations"`    // vus: total number, 0 = until the time is over
	MaxIterations       int64       `json:"maxIterations"` // rate: stop after this many
	RateLimit           float64     `json:"rateLimit"`     // vus: iterations per second for all users
	ThinkTimeMs         int         `json:"thinkTimeMs"`
	ThinkJitterMs       int         `json:"thinkJitterMs"`
	MaxInFlight         int         `json:"maxInFlight"`
	Saturation          string      `json:"saturation"` // drop or queue
	TimeoutMs           int         `json:"timeoutMs"`
	KeepAlive           *bool       `json:"keepAlive"`
	Insecure            bool        `json:"insecure"`
	FollowRedirects     *bool       `json:"followRedirects"`
	AbortOnErrorRatePct float64     `json:"abortOnErrorRatePct"`
	AbortMinSamples     int64       `json:"abortMinSamples"`
	GracefulStopSec     float64     `json:"gracefulStopSec"`
	Thresholds          []Threshold `json:"thresholds"`
	Data                RunData     `json:"data"`
	TrackCallbacks      bool        `json:"trackCallbacks"`
	CallbackTimeoutMs   int         `json:"callbackTimeoutMs"`
	FailedSamples       int         `json:"failedSamples"`
	UntilDone           bool        `json:"untilDone,omitempty"` // set when all of MaxIterations are sent, whatever time it takes
}

func DefaultRun() RunConfig {
	return RunConfig{Mode: "rate", TPS: 10, DurationSec: 30, Stages: []Stage{}, VUs: 10, MaxInFlight: 200, Saturation: "drop", TimeoutMs: 30000, KeepAlive: Bool(true),
		FollowRedirects: Bool(true), AbortMinSamples: 100, GracefulStopSec: 10, Thresholds: []Threshold{}, Data: RunData{Rows: []map[string]any{}, Mode: "sequential"},
		CallbackTimeoutMs: 30000, FailedSamples: 25}
}
