// Package metricsref keeps METRICS.md, the reference of gotd's metrics, in
// step with the code: its test creates every component that has metrics
// with a meter provider that records the instruments, and compares them
// with the file (go test ./telegram/internal/metricsref -update rewrites
// it).
package metricsref
