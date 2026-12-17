package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/go-redis/redis/v8"
	"github.com/joho/godotenv"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// App struct para injeção de dependência
type App struct {
	RedisClient         *redis.Client
	SqsSvc              *sqs.SQS
	SqsQueueURL         string
	HttpClient          *http.Client
	FlagServiceURL      string
	TargetingServiceURL string
}

func main() {
	_ = godotenv.Load() // Carrega .env para dev local

	// O contexto é cancelado no SIGTERM que o Kubernetes manda ao remover o
	// pod (rollout, scale down, self-healing): dá tempo de terminar as
	// requisições em curso e de enviar os últimos spans ao Collector.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	shutdownTelemetry, err := setupTelemetry(ctx, "evaluation-service")
	if err != nil {
		log.Fatalf("Não foi possível iniciar a telemetria: %v", err)
	}

	// --- Configuração ---
	port := os.Getenv("PORT")
	if port == "" {
		port = "8004"
	}

	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		log.Fatal("REDIS_URL deve ser definida (ex: redis://localhost:6379)")
	}

	flagSvcURL := os.Getenv("FLAG_SERVICE_URL")
	if flagSvcURL == "" {
		log.Fatal("FLAG_SERVICE_URL deve ser definida")
	}

	targetingSvcURL := os.Getenv("TARGETING_SERVICE_URL")
	if targetingSvcURL == "" {
		log.Fatal("TARGETING_SERVICE_URL deve ser definida")
	}

	// SQS é opcional no dev local, mas obrigatório em prod
	sqsQueueURL := os.Getenv("AWS_SQS_URL")
	awsRegion := os.Getenv("AWS_REGION")
	if sqsQueueURL == "" {
		log.Println("Atenção: AWS_SQS_URL não definida. Eventos não serão enviados.")
	}
	if awsRegion == "" && sqsQueueURL != "" {
		log.Fatal("AWS_REGION deve ser definida para usar SQS")
	}

	// --- Inicializa Clientes ---

	// Cliente Redis
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		log.Fatalf("Não foi possível parsear a URL do Redis: %v", err)
	}
	rdb := redis.NewClient(opt)
	if _, err := rdb.Ping(ctx).Result(); err != nil {
		log.Fatalf("Não foi possível conectar ao Redis: %v", err)
	}
	log.Println("Conectado ao Redis com sucesso!")

	// Cliente SQS (AWS SDK)
	var sqsSvc *sqs.SQS
	if sqsQueueURL != "" {
		awsConfig := &aws.Config{Region: aws.String(awsRegion)}

		// Suporte a endpoint customizado (ex: LocalStack no ambiente local).
		// O aws-sdk-go v1 não lê AWS_ENDPOINT_URL automaticamente, diferente
		// do boto3, então é preciso passar o endpoint explicitamente.
		// Em produção a variável fica vazia e o SDK usa os endpoints da AWS.
		if awsEndpoint := os.Getenv("AWS_ENDPOINT_URL"); awsEndpoint != "" {
			awsConfig.Endpoint = aws.String(awsEndpoint)
			awsConfig.S3ForcePathStyle = aws.Bool(true)
			log.Printf("Usando endpoint AWS customizado: %s", awsEndpoint)
		}

		sess, err := session.NewSession(awsConfig)
		if err != nil {
			log.Fatalf("Não foi possível criar sessão AWS: %v", err)
		}
		sqsSvc = sqs.New(sess)
		log.Println("Cliente SQS inicializado com sucesso.")
	}

	// Cliente HTTP (com timeout). O transport do otelhttp cria um span de
	// cliente por chamada e injeta o header `traceparent`: é isso que liga
	// o trace do evaluation-service aos do flag-service e do targeting-service.
	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: otelhttp.NewTransport(http.DefaultTransport),
	}

	// Cria a instância da App
	app := &App{
		RedisClient:         rdb,
		SqsSvc:              sqsSvc,
		SqsQueueURL:         sqsQueueURL,
		HttpClient:          httpClient,
		FlagServiceURL:      flagSvcURL,
		TargetingServiceURL: targetingSvcURL,
	}

	server := &http.Server{
		Addr:    ":" + port,
		Handler: app.routes(),
		// Timeouts explícitos: sem eles um cliente lento (ou malicioso) prende
		// a conexão indefinidamente (ataque do tipo Slowloris).
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Printf("Serviço de Avaliação (Go) rodando na porta %s", port)
		serverErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Printf("Servidor parou com erro: %v", err)
		}
	case <-ctx.Done():
		log.Println("Sinal de desligamento recebido: encerrando o servidor.")
	}

	// Desligamento gracioso: termina as requisições em curso e só então
	// envia o que restou de spans e métricas.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Erro ao encerrar o servidor HTTP: %v", err)
	}
	if err := shutdownTelemetry(shutdownCtx); err != nil {
		log.Printf("Erro ao encerrar a telemetria: %v", err)
	}
	_ = rdb.Close()
}

// routes registra as rotas da API. Fica separado do main para os testes
// exercitarem o roteamento real sem Redis nem SQS.
//
// Cada rota de negócio é envolvida pelo otelhttp: um span de servidor por
// requisição, com nome "GET /evaluate" (baixa cardinalidade) e o contexto de
// trace extraído do header `traceparent`, se vier. O /health fica de fora de
// propósito: as probes do Kubernetes batem nele a cada poucos segundos e só
// gerariam ruído no APM e nas métricas de taxa de requisições.
func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", a.healthHandler)
	mux.Handle("/evaluate", traced("/evaluate", http.HandlerFunc(a.evaluationHandler)))
	return mux
}

// traced instrumenta um handler com o otelhttp usando a rota como nome. O
// atributo http.route vira dimensão das métricas geradas a partir dos spans
// (connector spanmetrics do Collector): taxa, erros e latência por rota.
func traced(route string, h http.Handler) http.Handler {
	withRoute := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("http.route", route))
		h.ServeHTTP(w, r)
	})
	return otelhttp.NewHandler(withRoute, route,
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return r.Method + " " + route
		}),
	)
}
