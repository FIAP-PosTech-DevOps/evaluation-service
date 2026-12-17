package main

import (
	"context"
	"encoding/json"
	"path"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sqs"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Evento que será enviado para a fila
type EvaluationEvent struct {
	UserID    string    `json:"user_id"`
	FlagName  string    `json:"flag_name"`
	Result    bool      `json:"result"`
	Timestamp time.Time `json:"timestamp"`
}

// sendEvaluationEvent envia um evento para a fila SQS.
//
// Propagação de contexto pela fila: o header `traceparent` não atravessa o
// SQS sozinho. Ele vai nos MessageAttributes da mensagem (o mesmo formato W3C
// dos headers HTTP), e o analytics-service o extrai ao consumir. Sem isso o
// analytics apareceria solto no Service Map, sem ligação com o evaluation.
func (a *App) sendEvaluationEvent(ctx context.Context, userID, flagName string, result bool) {
	// Se a URL da fila não foi configurada, apenas loga localmente e sai.
	if a.SqsSvc == nil || a.SqsQueueURL == "" {
		logf(ctx, "[SQS_DISABLED] Evento: User '%s', Flag '%s', Result '%t'", userID, flagName, result)
		return
	}

	queueName := path.Base(a.SqsQueueURL)
	ctx, span := tracer.Start(ctx, "send "+queueName,
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("messaging.system", "aws_sqs"),
			attribute.String("messaging.destination.name", queueName),
			attribute.String("messaging.operation.type", "send"),
		),
	)
	defer span.End()

	event := EvaluationEvent{
		UserID:    userID,
		FlagName:  flagName,
		Result:    result,
		Timestamp: time.Now().UTC(),
	}

	body, err := json.Marshal(event)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "erro ao serializar evento")
		logf(ctx, "Erro ao serializar evento SQS: %v", err)
		return
	}

	// Envia a mensagem
	out, err := a.SqsSvc.SendMessageWithContext(ctx, &sqs.SendMessageInput{
		MessageBody:       aws.String(string(body)),
		QueueUrl:          aws.String(a.SqsQueueURL),
		MessageAttributes: traceContextAttributes(ctx),
	})

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "erro ao enviar mensagem")
		logf(ctx, "Erro ao enviar mensagem para SQS: %v", err)
		return
	}
	span.SetAttributes(attribute.String("messaging.message.id", aws.StringValue(out.MessageId)))
	logf(ctx, "Evento de avaliação enviado para SQS (Flag: %s)", flagName)
}

// traceContextAttributes serializa o contexto de trace (traceparent,
// tracestate, baggage) em MessageAttributes do SQS. O SQS aceita até 10
// atributos por mensagem; o W3C usa no máximo 3.
func traceContextAttributes(ctx context.Context) map[string]*sqs.MessageAttributeValue {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if len(carrier) == 0 {
		return nil
	}
	attrs := make(map[string]*sqs.MessageAttributeValue, len(carrier))
	for k, v := range carrier {
		attrs[k] = &sqs.MessageAttributeValue{
			DataType:    aws.String("String"),
			StringValue: aws.String(v),
		}
	}
	return attrs
}
