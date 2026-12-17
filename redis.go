package main

import (
	"context"
	"errors"
	"time"

	"github.com/go-redis/redis/v8"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Spans das chamadas ao Redis (cache das decisões).
//
// O go-redis v8 só tem instrumentação OTel num módulo antigo
// (redisotel/v8), preso a versões do SDK que não conversam com as atuais.
// Dois spans de cliente feitos à mão resolvem: com os atributos
// db.system.name/db.operation.name da convenção semântica, o APM reconhece
// o Redis como banco e o desenha no Service Map.

func (a *App) redisGet(ctx context.Context, key string) (string, error) {
	ctx, span := startRedisSpan(ctx, "GET")
	defer span.End()

	val, err := a.RedisClient.Get(ctx, key).Result()
	switch {
	case errors.Is(err, redis.Nil):
		// Chave inexistente é cache miss, não erro.
		span.SetAttributes(attribute.Bool("cache.hit", false))
	case err != nil:
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	default:
		span.SetAttributes(attribute.Bool("cache.hit", true))
	}
	return val, err
}

func (a *App) redisSet(ctx context.Context, key string, value any, ttl time.Duration) error {
	ctx, span := startRedisSpan(ctx, "SET")
	defer span.End()

	err := a.RedisClient.Set(ctx, key, value, ttl).Err()
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

func startRedisSpan(ctx context.Context, operation string) (context.Context, trace.Span) {
	return tracer.Start(ctx, operation,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system.name", "redis"),
			attribute.String("db.system", "redis"), // nome antigo, ainda lido por alguns APMs
			attribute.String("db.operation.name", operation),
		),
	)
}
