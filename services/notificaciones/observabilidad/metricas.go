package observabilidad

// Metricas en el formato de texto de Prometheus, escritas a mano con la
// biblioteca estandar. Prometheus pide GET /metrics cada 15 s y guarda los
// numeros; Grafana los grafica.
//
// Hay tres tipos, los mismos que usa Prometheus:
//   - Contador: solo sube (peticiones atendidas, eventos publicados...).
//     Grafana calcula "por segundo" con rate().
//   - Histograma: cuenta observaciones por rangos (cubetas). Sirve para
//     tiempos de respuesta: con histogram_quantile() sale el percentil 95.
//   - Medidor: un valor que sube y baja (goroutines, memoria), que se lee
//     en el momento de la consulta.

import (
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type serie struct {
	valores []string
	valor   float64  // contador
	cubetas []uint64 // histograma: cuantas observaciones cayeron <= cada limite
	suma    float64
	cuenta  uint64
}

type familia struct {
	nombre, ayuda, tipo string
	etiquetas           []string
	limites             []float64 // solo histogramas
	medir               func() float64

	mu     sync.Mutex
	series map[string]*serie
}

var (
	muRegistro sync.Mutex
	registro   []*familia
)

func registrar(f *familia) *familia {
	f.series = map[string]*serie{}
	muRegistro.Lock()
	registro = append(registro, f)
	muRegistro.Unlock()
	return f
}

func (f *familia) serie(valores []string) *serie {
	if len(valores) != len(f.etiquetas) {
		panic(fmt.Sprintf("metrica %s: se esperaban %d etiquetas, llegaron %d",
			f.nombre, len(f.etiquetas), len(valores)))
	}
	clave := strings.Join(valores, "\x00")
	s := f.series[clave]
	if s == nil {
		s = &serie{valores: append([]string(nil), valores...)}
		if f.limites != nil {
			s.cubetas = make([]uint64, len(f.limites))
		}
		f.series[clave] = s
	}
	return s
}

// ------------------------------------------------------------ contador

type Contador struct{ f *familia }

func NuevoContador(nombre, ayuda string, etiquetas ...string) *Contador {
	return &Contador{registrar(&familia{nombre: nombre, ayuda: ayuda, tipo: "counter", etiquetas: etiquetas})}
}

// Inc suma 1 a la serie con esos valores de etiqueta.
func (c *Contador) Inc(valores ...string) {
	c.f.mu.Lock()
	c.f.serie(valores).valor++
	c.f.mu.Unlock()
}

// ------------------------------------------------------------ histograma

type Histograma struct{ f *familia }

func NuevoHistograma(nombre, ayuda string, limites []float64, etiquetas ...string) *Histograma {
	return &Histograma{registrar(&familia{nombre: nombre, ayuda: ayuda, tipo: "histogram",
		etiquetas: etiquetas, limites: limites})}
}

func (h *Histograma) Observar(v float64, valores ...string) {
	h.f.mu.Lock()
	s := h.f.serie(valores)
	for i, limite := range h.f.limites {
		if v <= limite {
			s.cubetas[i]++
		}
	}
	s.suma += v
	s.cuenta++
	h.f.mu.Unlock()
}

// ------------------------------------------------------------ medidor

// NuevoMedidor registra un valor que se calcula al momento de la consulta.
func NuevoMedidor(nombre, ayuda string, medir func() float64) {
	registrar(&familia{nombre: nombre, ayuda: ayuda, tipo: "gauge", medir: medir})
}

// ------------------------------------------------------------ las del proyecto

var (
	PeticionesHTTP = NuevoContador("http_peticiones_total",
		"Peticiones HTTP atendidas por este servicio.", "metodo", "ruta", "codigo")
	DuracionHTTP = NuevoHistograma("http_duracion_segundos",
		"Tiempo en responder una peticion HTTP.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}, "metodo", "ruta")
	LlamadasHTTP = NuevoContador("http_cliente_peticiones_total",
		"Llamadas HTTP que este servicio hizo a otros.", "destino", "codigo")
	EventosPublicados = NuevoContador("kafka_eventos_publicados_total",
		"Eventos publicados en Kafka.", "topico", "resultado")
	EventosProcesados = NuevoContador("kafka_eventos_procesados_total",
		"Eventos de Kafka procesados por este servicio.", "topico", "resultado")
)

var inicio = time.Now()

func registrarMedidores(servicio, instancia string) {
	NuevoMedidor("go_goroutines", "Goroutines vivas.", func() float64 {
		return float64(runtime.NumGoroutine())
	})
	NuevoMedidor("go_memoria_heap_bytes", "Memoria en uso en el heap.", func() float64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return float64(m.HeapAlloc)
	})
	NuevoMedidor("proceso_inicio_segundos", "Hora de arranque (segundos desde 1970).", func() float64 {
		return float64(inicio.Unix())
	})
	info := registrar(&familia{nombre: "servicio_info", ayuda: "Servicio e instancia (siempre 1).",
		tipo: "gauge", etiquetas: []string{"servicio", "instancia"}})
	info.serie([]string{servicio, instancia}).valor = 1
}

// ------------------------------------------------------------ GET /metrics

func escapar(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return strings.ReplaceAll(v, "\n", `\n`)
}

func etiquetas(nombres, valores []string, extra string) string {
	partes := make([]string, 0, len(nombres)+1)
	for i, n := range nombres {
		partes = append(partes, n+`="`+escapar(valores[i])+`"`)
	}
	if extra != "" {
		partes = append(partes, extra)
	}
	if len(partes) == 0 {
		return ""
	}
	return "{" + strings.Join(partes, ",") + "}"
}

func numero(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// MetricasHandler escribe todas las metricas registradas.
func MetricasHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var b strings.Builder

	muRegistro.Lock()
	familias := append([]*familia(nil), registro...)
	muRegistro.Unlock()

	for _, f := range familias {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", f.nombre, f.ayuda, f.nombre, f.tipo)
		if f.medir != nil {
			fmt.Fprintf(&b, "%s %s\n", f.nombre, numero(f.medir()))
			continue
		}
		f.mu.Lock()
		claves := make([]string, 0, len(f.series))
		for k := range f.series {
			claves = append(claves, k)
		}
		sort.Strings(claves)
		for _, k := range claves {
			s := f.series[k]
			if f.tipo != "histogram" {
				fmt.Fprintf(&b, "%s%s %s\n", f.nombre, etiquetas(f.etiquetas, s.valores, ""), numero(s.valor))
				continue
			}
			for i, limite := range f.limites {
				fmt.Fprintf(&b, "%s_bucket%s %d\n", f.nombre,
					etiquetas(f.etiquetas, s.valores, `le="`+numero(limite)+`"`), s.cubetas[i])
			}
			fmt.Fprintf(&b, "%s_bucket%s %d\n", f.nombre, etiquetas(f.etiquetas, s.valores, `le="+Inf"`), s.cuenta)
			fmt.Fprintf(&b, "%s_sum%s %s\n", f.nombre, etiquetas(f.etiquetas, s.valores, ""), numero(s.suma))
			fmt.Fprintf(&b, "%s_count%s %d\n", f.nombre, etiquetas(f.etiquetas, s.valores, ""), s.cuenta)
		}
		f.mu.Unlock()
	}
	w.Write([]byte(b.String()))
}
