package observabilidad

// Trazas distribuidas, escritas a mano con la biblioteca estandar.
//
// Una TRAZA es todo lo que provoco una accion del usuario, aunque haya pasado
// por varios servicios y por Kafka. Esta hecha de SPANS: cada span es un
// tramo con nombre, inicio y duracion ("POST /inscripciones" en
// inscripciones, "GET alumnos" desde inscripciones, "procesar
// lugares.liberados" en inscripciones...). Todos los spans de una traza
// comparten el mismo trace id, y cada uno dice quien es su padre.
//
// Para que la traza cruce de un servicio a otro, el id viaja en el header
// "traceparent" (estandar W3C Trace Context), tanto en las llamadas HTTP como
// en los mensajes de Kafka:
//
//	traceparent: 00-<trace id, 32 hex>-<span padre, 16 hex>-01
//
// Al terminar, cada span se manda a Jaeger en formato Zipkin v2 (JSON).
// Jaeger junta los spans por trace id y dibuja la linea de tiempo.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"sync"
	"time"
)

// Tipos de span (los de Zipkin).
const (
	Servidor   = "SERVER"
	Cliente    = "CLIENT"
	Productor  = "PRODUCER"
	Consumidor = "CONSUMER"
	Interno    = ""
)

type Span struct {
	TraceID string
	ID      string
	PadreID string
	Nombre  string
	Tipo    string

	inicio time.Time
	mu     sync.Mutex
	remoto string
	tags   map[string]string
}

type claveSpan struct{}

// SpanDe regresa el span que viaja en el contexto (o nil).
func SpanDe(ctx context.Context) *Span {
	s, _ := ctx.Value(claveSpan{}).(*Span)
	return s
}

// TraceID del contexto, para escribirlo en los logs ("" si no hay).
func TraceID(ctx context.Context) string {
	if s := SpanDe(ctx); s != nil {
		return s.TraceID
	}
	return ""
}

func idAleatorio(bytes int) string {
	b := make([]byte, bytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func nuevo(nombre, tipo string) *Span {
	return &Span{ID: idAleatorio(8), Nombre: nombre, Tipo: tipo, inicio: time.Now(), tags: map[string]string{}}
}

// IniciarSpan crea un span hijo del que traiga ctx; si no trae, empieza una
// traza nueva.
func IniciarSpan(ctx context.Context, nombre, tipo string) (context.Context, *Span) {
	s := nuevo(nombre, tipo)
	if padre := SpanDe(ctx); padre != nil {
		s.TraceID, s.PadreID = padre.TraceID, padre.ID
	} else {
		s.TraceID = idAleatorio(16)
	}
	return context.WithValue(ctx, claveSpan{}, s), s
}

var formatoTraceparent = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}$`)

// ContinuarSpan sigue una traza que viene de otro servicio: el nuevo span es
// hijo del span remoto que dice el traceparent. Si el header no viene o no es
// valido, empieza una traza nueva.
func ContinuarSpan(ctx context.Context, traceparent, nombre, tipo string) (context.Context, *Span) {
	m := formatoTraceparent.FindStringSubmatch(traceparent)
	if m == nil {
		return IniciarSpan(ctx, nombre, tipo)
	}
	s := nuevo(nombre, tipo)
	s.TraceID, s.PadreID = m[1], m[2]
	return context.WithValue(ctx, claveSpan{}, s), s
}

// Traceparent es el header que se manda al siguiente servicio.
func (s *Span) Traceparent() string { return "00-" + s.TraceID + "-" + s.ID + "-01" }

func (s *Span) Etiqueta(clave, valor string) {
	s.mu.Lock()
	s.tags[clave] = valor
	s.mu.Unlock()
}

// Remoto anota con quien hablo este span (para los spans de cliente).
func (s *Span) Remoto(servicio string) { s.remoto = servicio }

// Error marca el span como fallido; Jaeger lo pinta en rojo.
func (s *Span) Error(err error) {
	if err != nil {
		s.Etiqueta("error", err.Error())
	}
}

// Terminar cierra el span y lo forma para mandarse a Jaeger.
func (s *Span) Terminar() {
	dur := time.Since(s.inicio).Microseconds()
	if dur < 1 {
		dur = 1
	}
	s.mu.Lock()
	z := spanZipkin{
		TraceID: s.TraceID, ID: s.ID, ParentID: s.PadreID, Name: s.Nombre, Kind: s.Tipo,
		Timestamp: s.inicio.UnixMicro(), Duration: dur,
		Local: punto{ServiceName: nombreServicio}, Tags: s.tags,
	}
	s.mu.Unlock()
	if s.remoto != "" {
		z.Remote = &punto{ServiceName: s.remoto}
	}
	exportar(z)
}

// ------------------------------------------------------------ exportador

type punto struct {
	ServiceName string `json:"serviceName"`
}

type spanZipkin struct {
	TraceID   string            `json:"traceId"`
	ID        string            `json:"id"`
	ParentID  string            `json:"parentId,omitempty"`
	Name      string            `json:"name"`
	Kind      string            `json:"kind,omitempty"`
	Timestamp int64             `json:"timestamp"`
	Duration  int64             `json:"duration"`
	Local     punto             `json:"localEndpoint"`
	Remote    *punto            `json:"remoteEndpoint,omitempty"`
	Tags      map[string]string `json:"tags,omitempty"`
}

var (
	nombreServicio = "desconocido"
	cola           chan spanZipkin // nil = no se exporta (docker compose)
)

// iniciarExportador arranca la goroutine que manda los spans a Jaeger en
// lotes: cada segundo o cada 200 spans, lo que pase primero. Si Jaeger no
// esta, los spans se tiran: la observabilidad nunca debe tumbar al servicio.
func iniciarExportador(transporte http.RoundTripper) {
	url := os.Getenv("ZIPKIN_URL") // https://jaeger:9411/api/v2/spans
	if url == "" {
		return
	}
	cola = make(chan spanZipkin, 2000)
	cliente := &http.Client{Timeout: 5 * time.Second, Transport: transporte}
	go func() {
		lote := make([]spanZipkin, 0, 200)
		reloj := time.NewTicker(time.Second)
		var ultimoAviso time.Time
		enviar := func() {
			if len(lote) == 0 {
				return
			}
			cuerpo, _ := json.Marshal(lote)
			lote = lote[:0]
			resp, err := cliente.Post(url, "application/json", bytes.NewReader(cuerpo))
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode >= 300 {
					err = &errorHTTP{resp.StatusCode}
				}
			}
			if err != nil && time.Since(ultimoAviso) > time.Minute {
				ultimoAviso = time.Now()
				slog.Warn("no se pudieron mandar trazas a Jaeger", "error", err.Error())
			}
		}
		for {
			select {
			case z := <-cola:
				lote = append(lote, z)
				if len(lote) >= 200 {
					enviar()
				}
			case <-reloj.C:
				enviar()
			}
		}
	}()
	slog.Info("trazas: se mandan a " + url)
}

type errorHTTP struct{ codigo int }

func (e *errorHTTP) Error() string { return "jaeger respondio " + http.StatusText(e.codigo) }

func exportar(z spanZipkin) {
	if cola == nil {
		return
	}
	select {
	case cola <- z:
	default: // cola llena: se tira el span
	}
}
