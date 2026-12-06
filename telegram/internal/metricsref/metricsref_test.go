package metricsref

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/fleet"
	"github.com/gotd/td/telegram/headroom"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/telegram/updates/audit"
	"github.com/gotd/td/telegram/updates/gaprecovery"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"
)

var update = flag.Bool("update", false, "rewrite METRICS.md")

const refPath = "../../../METRICS.md"

type instrument struct {
	Scope, Name, Kind, Unit, Desc string
}

type recorder struct{ list []instrument }

type recProvider struct {
	metric.MeterProvider
	r *recorder
}

func (p recProvider) Meter(name string, _ ...metric.MeterOption) metric.Meter {
	return recMeter{Meter: noop.NewMeterProvider().Meter(name), scope: name, r: p.r}
}

type recMeter struct {
	metric.Meter
	scope string
	r     *recorder
}

func (m recMeter) add(name, kind, unit, desc string) {
	m.r.list = append(m.r.list, instrument{Scope: m.scope, Name: name, Kind: kind, Unit: unit, Desc: desc})
}

func (m recMeter) Int64Counter(name string, o ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	c := metric.NewInt64CounterConfig(o...)
	m.add(name, "counter", c.Unit(), c.Description())
	return m.Meter.Int64Counter(name, o...)
}

func (m recMeter) Int64UpDownCounter(name string, o ...metric.Int64UpDownCounterOption) (metric.Int64UpDownCounter, error) {
	c := metric.NewInt64UpDownCounterConfig(o...)
	m.add(name, "updown counter", c.Unit(), c.Description())
	return m.Meter.Int64UpDownCounter(name, o...)
}

func (m recMeter) Int64Histogram(name string, o ...metric.Int64HistogramOption) (metric.Int64Histogram, error) {
	c := metric.NewInt64HistogramConfig(o...)
	m.add(name, "histogram", c.Unit(), c.Description())
	return m.Meter.Int64Histogram(name, o...)
}

func (m recMeter) Float64Histogram(name string, o ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	c := metric.NewFloat64HistogramConfig(o...)
	m.add(name, "histogram", c.Unit(), c.Description())
	return m.Meter.Float64Histogram(name, o...)
}

func (m recMeter) Int64ObservableCounter(name string, o ...metric.Int64ObservableCounterOption) (metric.Int64ObservableCounter, error) {
	c := metric.NewInt64ObservableCounterConfig(o...)
	m.add(name, "observable counter", c.Unit(), c.Description())
	return m.Meter.Int64ObservableCounter(name, o...)
}

func (m recMeter) Int64ObservableGauge(name string, o ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	c := metric.NewInt64ObservableGaugeConfig(o...)
	m.add(name, "gauge", c.Unit(), c.Description())
	return m.Meter.Int64ObservableGauge(name, o...)
}

// promName is the name Prometheus gives the metric over OTLP with dots
// kept (UTF-8 names): counters get _total, seconds _seconds, bytes _bytes.
func (m recMeter) Float64ObservableGauge(name string, o ...metric.Float64ObservableGaugeOption) (metric.Float64ObservableGauge, error) {
	c := metric.NewFloat64ObservableGaugeConfig(o...)
	m.add(name, "gauge", c.Unit(), c.Description())
	return m.Meter.Float64ObservableGauge(name, o...)
}

func promName(in instrument) string {
	name := in.Name
	// The unit is added unless the name already ends with it.
	suffix := map[string]string{"s": "seconds", "By": "bytes"}[in.Unit]
	if suffix != "" && !strings.HasSuffix(name, suffix) {
		name += "_" + suffix
	}
	if strings.Contains(in.Kind, "counter") && in.Kind != "updown counter" {
		name += "_total"
	}
	return name
}

func collect(t *testing.T) []instrument {
	r := &recorder{}
	mp := recProvider{MeterProvider: noop.NewMeterProvider(), r: r}

	_ = telegram.NewClient(1, "hash", telegram.Options{MeterProvider: mp, NoUpdates: true})
	_ = updates.New(updates.Config{MeterProvider: mp, Handler: telegram.UpdateHandlerFunc(nil)})
	_ = downloader.NewDownloader().WithMeterProvider(mp)
	// Scheduler instruments are created by Instrument, on the caller's
	// meter; listed under the downloader.
	_, err := downloader.NewScheduler(downloader.SchedulerOptions{}).
		Instrument(mp.Meter("github.com/gotd/td/telegram/downloader"))
	require.NoError(t, err)
	api := tg.NewClient(tgmock.Invoker(nil))
	_ = gaprecovery.New(api, gaprecovery.Options{MeterProvider: mp})
	_ = audit.New(api, audit.Options{MeterProvider: mp})
	_, err = fleet.New(fleet.Options{MeterProvider: mp})
	require.NoError(t, err)
	_, err = headroom.New(headroom.Options{MeterProvider: mp})
	require.NoError(t, err)

	sort.SliceStable(r.list, func(i, j int) bool {
		if r.list[i].Scope != r.list[j].Scope {
			return r.list[i].Scope < r.list[j].Scope
		}
		return r.list[i].Name < r.list[j].Name
	})
	// A provider may be asked twice for the same instrument.
	var out []instrument
	for i, in := range r.list {
		if i > 0 && in == r.list[i-1] {
			continue
		}
		out = append(out, in)
	}
	require.NotEmpty(t, out)
	return out
}

func render(list []instrument) []byte {
	var b bytes.Buffer
	b.WriteString(`# Metrics

<!-- Generated by go test ./telegram/internal/metricsref -update. Do not edit. -->

gotd reports OpenTelemetry metrics when a MeterProvider is set:
telegram.Options.MeterProvider (client, connections, requests, file pools),
updates.Config.MeterProvider (updates manager), Downloader.WithMeterProvider,
gaprecovery.Options.MeterProvider, audit.Options.MeterProvider,
fleet.Options.MeterProvider and
headroom.Options.MeterProvider. Metrics
carry no account attribute: for a few accounts give each client its own
provider, or add instrumentation attributes, to tell them apart; for
hundreds share one provider and watch the accounts with package fleet.

The Prometheus column is the name over OTLP with UTF-8 names kept (counters
get _total, seconds _seconds, bytes _bytes; histograms add _bucket, _sum
and _count).
`)
	scope := ""
	for _, in := range list {
		if in.Scope != scope {
			scope = in.Scope
			fmt.Fprintf(&b, "\n## %s\n\n| Name | Kind | Unit | Prometheus | Description |\n| --- | --- | --- | --- | --- |\n", scope)
		}
		desc := strings.ReplaceAll(in.Desc, "|", `\|`)
		fmt.Fprintf(&b, "| `%s` | %s | %s | `%s` | %s |\n", in.Name, in.Kind, in.Unit, promName(in), desc)
	}
	return b.Bytes()
}

func TestReference(t *testing.T) {
	got := render(collect(t))
	if *update {
		require.NoError(t, os.WriteFile(refPath, got, 0o600))
		return
	}
	want, err := os.ReadFile(refPath)
	require.NoError(t, err, "run go test ./telegram/internal/metricsref -update")
	// Git may check the file out with CRLF line endings (Windows).
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	require.Equal(t, string(want), string(got),
		"METRICS.md is out of date: run go test ./telegram/internal/metricsref -update")
}

func TestEveryInstrumentDescribed(t *testing.T) {
	for _, in := range collect(t) {
		require.NotEmpty(t, in.Desc, "%s has no description", in.Name)
		require.NotEmpty(t, in.Unit, "%s has no unit", in.Name)
	}
}

// TestDashboard checks that every metric has a panel in the Grafana
// dashboard (_grafana/gen.py).
func TestDashboard(t *testing.T) {
	data, err := os.ReadFile("../../../_grafana/gotd.json")
	require.NoError(t, err)
	dashboard := string(data)
	for _, in := range collect(t) {
		// Histograms are queried by _bucket or _count.
		require.Contains(t, dashboard, `\"`+promName(in),
			"%s has no panel: add one to _grafana/gen.py and run python3 _grafana/gen.py > _grafana/gotd.json", in.Name)
	}
}

// TestAlerts checks that the alerting rules (_grafana/alerts.yml) use only
// metrics that exist, so a renamed metric can't silence an alert.
func TestAlerts(t *testing.T) {
	data, err := os.ReadFile("../../../_grafana/alerts.yml")
	require.NoError(t, err)
	known := map[string]bool{}
	for _, in := range collect(t) {
		name := promName(in)
		known[name] = true
		for _, s := range []string{"_bucket", "_count", "_sum"} {
			known[name+s] = true
		}
	}
	used := regexp.MustCompile(`"(gotd\.[a-z_.]+)"`).FindAllStringSubmatch(string(data), -1)
	require.NotEmpty(t, used)
	for _, m := range used {
		require.True(t, known[m[1]], "alerts.yml uses unknown metric %s", m[1])
	}
}
