// A program as others write them: OpenTelemetry's own SDK, which reads the standard variables. The tests
// build it. Its packages are those of qits-integrations-golib, so go.mod needs nothing for it.
package main

import (
	"context"
	"errors"
	"os"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/trace"
)

func main() {
	ctx := context.Background()
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		panic(err)
	}
	provider := trace.NewTracerProvider(trace.WithBatcher(exporter))
	_, span := provider.Tracer("lib").Start(ctx, "standard")
	span.RecordError(errors.New("password=planted-secret"))
	span.SetStatus(codes.Error, "token: planted-secret")
	span.End()
	if err := provider.Shutdown(ctx); err != nil {
		os.Exit(3)
	}
}
