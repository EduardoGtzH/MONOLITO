// Package observabilidad: los tres pilares (logs, metricas y trazas) solo con
// la biblioteca estandar de Go. Es el mismo paquete en cada servicio, igual
// que kafkax, auth y mtls.
//
//   - Logs: una linea JSON por evento (log/slog) con el trace_id. Alloy los
//     junta de todos los pods y los manda a Loki.
//   - Metricas: GET /metrics en el formato de Prometheus (metricas.go).
//   - Trazas: spans con el estandar W3C traceparent, enviados a Jaeger
//     (trazas.go).
//
// Grafana muestra los tres en un solo lugar, y de un log se salta a su traza.
package observabilidad

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

var (
	instancia = "desconocida"
	logsJSON  bool // en docker compose no se escribe una linea por peticion
)

// Iniciar se llama al principio de main. transporte es el que usa el
// servicio para salir (con mTLS en Kubernetes): por ahi se mandan las trazas.
func Iniciar(servicio, inst string, transporte http.RoundTripper) {
	nombreServicio, instancia = servicio, inst

	// LOG_FORMATO=json en Kubernetes. Con docker compose se queda el texto de
	// siempre, que es mas facil de leer en la terminal.
	if os.Getenv("LOG_FORMATO") == "json" {
		logsJSON = true
		h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
		slog.SetDefault(slog.New(h).With("servicio", servicio, "instancia", inst))
		// Los log.Printf que ya tenia el codigo tambien salen en JSON.
		log.SetFlags(0)
		log.SetOutput(puente{})
	}
	registrarMedidores(servicio, inst)
	iniciarExportador(transporte)
}

// puente manda cada log.Printf a slog, con el nivel adivinado por el texto.
type puente struct{}

func (puente) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\n")
	nivel := slog.LevelInfo
	minus := strings.ToLower(msg)
	switch {
	case strings.Contains(msg, "ADVERTENCIA"), strings.Contains(minus, "error"),
		strings.Contains(minus, "fallo"), strings.Contains(minus, "no se pudo"):
		nivel = slog.LevelWarn
	}
	slog.Default().Log(context.Background(), nivel, msg)
	return len(p), nil
}

// Log regresa el logger con el trace_id del contexto, para que en Grafana se
// pueda saltar del log a su traza.
func Log(ctx context.Context) *slog.Logger {
	if id := TraceID(ctx); id != "" {
		return slog.Default().With("trace_id", id)
	}
	return slog.Default()
}

// Detalle escribe un log solo en Kubernetes (LOG_FORMATO=json). Sirve para lo
// que en docker compose seria ruido, como una linea por cada evento de Kafka.
func Detalle(ctx context.Context, msg string, args ...any) {
	if logsJSON {
		Log(ctx).Info(msg, args...)
	}
}

// ------------------------------------------------------------ servidor HTTP

// grabadora guarda el codigo de respuesta y, si es un error, el texto.
type grabadora struct {
	http.ResponseWriter
	codigo int
	texto  []byte
}

func (g *grabadora) WriteHeader(c int) { g.codigo = c; g.ResponseWriter.WriteHeader(c) }
func (g *grabadora) Write(b []byte) (int, error) {
	if g.codigo >= 400 && len(g.texto) < 200 {
		g.texto = append(g.texto, b...)
	}
	return g.ResponseWriter.Write(b)
}

// Envolver rodea un handler con lo que toda peticion necesita: el header
// X-Instance-Id, un span de servidor (que sigue la traza del que llamo), las
// metricas y una linea de log. ruta es el patron ("/inscripciones/"), no la
// URL con ids: asi las metricas no tienen una serie por alumno.
func Envolver(ruta string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		inicio := time.Now()
		ctx, span := ContinuarSpan(r.Context(), r.Header.Get("traceparent"), r.Method+" "+ruta, Servidor)
		cliente := ""
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			cliente = r.TLS.PeerCertificates[0].Subject.CommonName
			span.Etiqueta("mtls.cliente", cliente)
		}
		span.Etiqueta("http.method", r.Method)
		span.Etiqueta("http.path", r.URL.Path)
		span.Etiqueta("instancia", instancia)

		w.Header().Set("X-Instance-Id", instancia)
		w.Header().Set("X-Trace-Id", span.TraceID)
		g := &grabadora{ResponseWriter: w, codigo: http.StatusOK}
		h(g, r.WithContext(ctx))

		dur := time.Since(inicio)
		codigo := strconv.Itoa(g.codigo)
		span.Etiqueta("http.status_code", codigo)
		if g.codigo >= 400 {
			span.Etiqueta("respuesta", strings.TrimSpace(string(g.texto)))
		}
		if g.codigo >= 500 {
			span.Etiqueta("error", "true")
		}
		span.Terminar()

		PeticionesHTTP.Inc(r.Method, ruta, codigo)
		DuracionHTTP.Observar(dur.Seconds(), r.Method, ruta)

		nivel := slog.LevelInfo
		if g.codigo >= 500 {
			nivel = slog.LevelError
		}
		if !logsJSON && nivel < slog.LevelError {
			return
		}
		attrs := []slog.Attr{
			slog.String("metodo", r.Method), slog.String("ruta", r.URL.Path),
			slog.Int("codigo", g.codigo), slog.Float64("ms", float64(dur.Microseconds())/1000),
			slog.String("trace_id", span.TraceID),
		}
		if cliente != "" {
			attrs = append(attrs, slog.String("cliente", cliente))
		}
		if g.codigo >= 400 {
			attrs = append(attrs, slog.String("respuesta", strings.TrimSpace(string(g.texto))))
		}
		slog.LogAttrs(ctx, nivel, "peticion", attrs...)
	}
}

// ------------------------------------------------------------ cliente HTTP

type transporteTrazado struct{ base http.RoundTripper }

// Transporte envuelve el transporte de salida: cada llamada a otro servicio
// es un span de cliente, y el traceparent viaja en el header para que el otro
// lado continue la misma traza.
func Transporte(base http.RoundTripper) http.RoundTripper {
	return transporteTrazado{base: base}
}

func (t transporteTrazado) RoundTrip(req *http.Request) (*http.Response, error) {
	destino := req.URL.Hostname()
	ctx, span := IniciarSpan(req.Context(), req.Method+" "+destino, Cliente)
	span.Remoto(destino)
	span.Etiqueta("http.method", req.Method)
	span.Etiqueta("http.url", req.URL.Path)

	req = req.Clone(ctx)
	req.Header.Set("traceparent", span.Traceparent())
	resp, err := t.base.RoundTrip(req)

	codigo := "error"
	if err != nil {
		span.Error(err)
	} else {
		codigo = strconv.Itoa(resp.StatusCode)
		span.Etiqueta("http.status_code", codigo)
		if resp.StatusCode >= 500 {
			span.Etiqueta("error", "true")
		}
	}
	span.Terminar()
	LlamadasHTTP.Inc(destino, codigo)
	return resp, err
}
