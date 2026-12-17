package main

// Telemetria (Fase 4): traces e métricas com OpenTelemetry, exportados por
// OTLP/HTTP para o OpenTelemetry Collector do cluster. O serviço não conhece
// New Relic, Prometheus nem Loki: quem decide para onde cada sinal vai é o
// Collector (gateway), configurado no repositório GitOps.
//
// Tudo vem das variáveis padrão do OpenTelemetry, definidas no Deployment:
//
//	OTEL_EXPORTER_OTLP_ENDPOINT  http://otel-gateway.observability.svc.cluster.local:4318
//	OTEL_SERVICE_NAME            evaluation-service
//	OTEL_RESOURCE_ATTRIBUTES     atributos extras (ex.: service.namespace=togglemaster)
//	OTEL_TRACES_SAMPLER          parentbased_always_on (padrão)
//
// Sem OTEL_EXPORTER_OTLP_ENDPOINT (testes, docker-compose antigo) a
// telemetria fica desligada: os providers continuam "noop" e nenhum dado
// sai do processo. O propagador W3C é registrado mesmo assim, para que o
// contexto de trace recebido continue sendo repassado adiante.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// instrumentationName identifica os spans criados à mão neste serviço.
const instrumentationName = "github.com/FIAP-PosTech-DevOps/evaluation-service"

// tracer é usado nos spans manuais (Redis e SQS). Enquanto setupTelemetry
// não roda, otel.Tracer devolve um tracer que delega ao provider global, que
// é noop por padrão: os testes não precisam configurar nada.
var tracer = otel.Tracer(instrumentationName)

// setupTelemetry configura os providers globais e devolve a função que
// esvazia os buffers no desligamento do pod.
func setupTelemetry(ctx context.Context, defaultServiceName string) (func(context.Context) error, error) {
	// W3C Trace Context + Baggage: o mesmo formato que a instrumentação
	// Python usa, então o trace atravessa Go -> Python -> Go sem tradução.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))

	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		log.Println("OTEL_EXPORTER_OTLP_ENDPOINT não definida: telemetria desligada.")
		return func(context.Context) error { return nil }, nil
	}

	// O nome padrão vem primeiro; OTEL_SERVICE_NAME e OTEL_RESOURCE_ATTRIBUTES
	// (WithFromEnv) sobrescrevem. Os atributos do Kubernetes (pod, namespace,
	// nó) são acrescentados pelo processor k8sattributes do Collector.
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", defaultServiceName)),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, fmt.Errorf("resource OTel: %w", err)
	}

	traceExporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("exporter de traces: %w", err)
	}
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExporter),
		sdktrace.WithResource(res),
	)

	metricExporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("exporter de métricas: %w", err), tracerProvider.Shutdown(ctx))
	}
	meterProvider := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter)),
		sdkmetric.WithResource(res),
	)

	otel.SetTracerProvider(tracerProvider)
	otel.SetMeterProvider(meterProvider)

	// Métricas do runtime Go (goroutines, GC, memória): aparecem no APM.
	if err := runtime.Start(); err != nil {
		log.Printf("Aviso: métricas de runtime desligadas: %v", err)
	}

	log.Printf("Telemetria OpenTelemetry ligada (OTLP: %s).", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))

	return func(ctx context.Context) error {
		return errors.Join(tracerProvider.Shutdown(ctx), meterProvider.Shutdown(ctx))
	}, nil
}

// logf escreve no log com o trace_id e o span_id da requisição. O Loki
// guarda a linha como veio; com o trace_id no texto, dá para sair de um
// trace no APM e achar os logs dele no Grafana ({...} |= "trace_id=<id>").
func logf(ctx context.Context, format string, args ...any) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		log.Printf(format, args...)
		return
	}
	log.Printf("trace_id=%s span_id=%s "+format,
		append([]any{sc.TraceID().String(), sc.SpanID().String()}, args...)...)
}
