// Package kafkax envuelve segmentio/kafka-go con las pocas funciones que usan
// los servicios. Es el mismo archivo en cada servicio, igual que consul.go:
// cada servicio es su propio modulo de Go y no comparten codigo.
//
// Esta basado en kafkax.go de kafka_example de la clase. La diferencia es
// que aqui los topicos no los crea el codigo: los crea el contenedor
// kafka-init al arrancar (ver kafka/crear-topicos.sh).
//
// En Kubernetes la conexion con Kafka va con TLS mutuo (paquete mtls), y cada
// evento lleva en sus headers el traceparent: asi la traza sigue de un
// servicio a otro aunque el camino pase por Kafka.
package kafkax

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/segmentio/kafka-go"

	"inscripciones.com/notificaciones/mtls"
	"inscripciones.com/notificaciones/observabilidad"
)

// Brokers lee KAFKA_BROKER del entorno. Puede ser una direccion o varias
// separadas por comas; en este proyecto solo hay un broker: kafka:9092 con
// docker compose, kafka:9093 (con TLS) en Kubernetes.
func Brokers() []string {
	v := os.Getenv("KAFKA_BROKER")
	if v == "" {
		v = "kafka:9092"
	}
	return strings.Split(v, ",")
}

// ------------------------------------------------------------ productor

// transporte es como sale el productor hacia Kafka: con el certificado del
// servicio si mTLS esta activo. kafka-go pone solo el ServerName ("kafka").
func transporte() *kafka.Transport {
	t := &kafka.Transport{ClientID: os.Getenv("INSTANCE_ID"), DialTimeout: 10 * time.Second}
	if mtls.Activo() {
		t.TLS = mtls.ConfigCliente("")
	}
	return t
}

// NewWriter crea un productor para UN topico.
func NewWriter(brokers []string, topic string) *kafka.Writer {
	return &kafka.Writer{
		Transport: transporte(),
		Addr:      kafka.TCP(brokers...),
		Topic:     topic,
		// particion = hash(clave). Todos los eventos con la misma clave caen
		// en la misma particion, y dentro de una particion Kafka respeta el
		// orden. Con la matricula como clave, los eventos de un alumno se
		// leen en el orden en que pasaron.
		Balancer: &kafka.Hash{},
		// El broker solo responde "listo" cuando ya guardo el evento.
		RequiredAcks: kafka.RequireAll,
		BatchTimeout: 10 * time.Millisecond,
	}
}

// Publish convierte el evento a JSON y lo escribe en el topico del writer.
// Espera como maximo 5 segundos: si Kafka no responde, quien llamo recibe el
// error en lugar de quedarse colgado.
//
// ctx trae la traza de quien publica: el evento sale con un span "publicar
// <topico>" y su traceparent viaja en los headers del mensaje.
//
// El error quiere decir "Kafka no confirmo", no "seguro no salio": el writer
// sigue reintentando unos segundos por su cuenta. Si Kafka regresa pronto, el
// evento llega tarde; si tarda mas, se pierde.
func Publish(ctx context.Context, w *kafka.Writer, clave string, evento interface{}) error {
	valor, err := json.Marshal(evento)
	if err != nil {
		return err
	}
	ctx, span := observabilidad.IniciarSpan(ctx, "publicar "+w.Topic, observabilidad.Productor)
	span.Remoto("kafka")
	span.Etiqueta("messaging.destination", w.Topic)
	span.Etiqueta("messaging.key", clave)

	// WithoutCancel: si la peticion HTTP termina, el evento igual se manda.
	envio, cancelar := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelar()
	err = w.WriteMessages(envio, kafka.Message{
		Key:     []byte(clave),
		Value:   valor,
		Headers: []kafka.Header{{Key: "traceparent", Value: []byte(span.Traceparent())}},
	})

	resultado := "ok"
	if err != nil {
		resultado = "error"
		span.Error(err)
	}
	span.Terminar()
	observabilidad.EventosPublicados.Inc(w.Topic, resultado)
	return err
}

// cabecera lee un header del mensaje ("" si no viene).
func cabecera(msg kafka.Message, clave string) string {
	for _, h := range msg.Headers {
		if h.Key == clave {
			return string(h.Value)
		}
	}
	return ""
}

// ------------------------------------------------------------ consumidor

// Handler procesa un mensaje. Devolver error significa "fallo, reintentalo".
type Handler func(ctx context.Context, msg kafka.Message) error

// Consume se une a un consumer group y procesa el topico hasta que ctx se
// cancela.
//
// Consumer group = cola. Las instancias con el MISMO groupID se reparten las
// particiones del topico: cada evento lo procesa solo una de ellas. Grupos
// DISTINTOS reciben cada uno su propia copia de todos los eventos.
//
// El offset se confirma (commit) DESPUES de que el handler termina bien. Si
// el servicio muere a la mitad, el evento se vuelve a entregar al regresar:
// entrega "al menos una vez". Por eso los handlers deben ser idempotentes:
// procesar dos veces el mismo evento no debe dar un resultado distinto.
func Consume(ctx context.Context, brokers []string, topic, groupID string, handle Handler) {
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers: brokers,
		Topic:   topic,
		GroupID: groupID,
		// Un grupo nuevo empieza desde el evento mas viejo, para no perder
		// lo que se publico antes de que el consumidor existiera.
		StartOffset: kafka.FirstOffset,
		MinBytes:    1,
		MaxBytes:    10e6,
		// Cada pedido de mensajes espera a lo mucho 1 s a que lleguen datos.
		// El default de kafka-go es 10 s, y mientras un pedido espera, la
		// instancia no puede soltar ni recibir particiones: al apagar una
		// instancia, la otra tardaba hasta 15 s en tomar su lugar.
		MaxWait: time.Second,
		Dialer:  dialer(),
	})
	// Close avisa al grupo que esta instancia se va, y sus particiones pasan
	// a las demas al momento en lugar de esperar 30 segundos.
	defer r.Close()

	log.Printf("[kafka] grupo %q escuchando el topico %s", groupID, topic)
	for {
		msg, err := r.FetchMessage(ctx) // a diferencia de ReadMessage, no hace commit solo
		if err != nil {
			if ctx.Err() != nil {
				return // apagado normal
			}
			log.Printf("[kafka] error leyendo %s: %v", topic, err)
			time.Sleep(time.Second)
			continue
		}

		// La traza sigue desde quien publico el evento (header traceparent).
		ctxMsg, span := observabilidad.ContinuarSpan(ctx, cabecera(msg, "traceparent"),
			"procesar "+topic, observabilidad.Consumidor)
		span.Etiqueta("messaging.destination", topic)
		span.Etiqueta("messaging.consumer_group", groupID)
		span.Etiqueta("messaging.partition", strconv.Itoa(msg.Partition))
		span.Etiqueta("messaging.offset", strconv.FormatInt(msg.Offset, 10))

		resultado := "ok"
		if err := processWithRetry(ctxMsg, handle, msg, 3); err != nil {
			if ctx.Err() != nil {
				// Nos estamos apagando a la mitad: sin commit, el evento se
				// le entrega a otra instancia o a esta misma cuando regrese.
				return
			}
			// En produccion se mandaria a un topico de "cartas muertas"
			// (dead letter queue) para revisarlo a mano.
			log.Printf("[kafka] se descarta %s particion=%d offset=%d: %v",
				topic, msg.Partition, msg.Offset, err)
			resultado = "descartado"
			span.Error(err)
		}
		span.Terminar()
		observabilidad.EventosProcesados.Inc(topic, resultado)
		observabilidad.Detalle(ctxMsg, "evento procesado", "topico", topic,
			"particion", msg.Partition, "offset", msg.Offset, "resultado", resultado)

		if err := r.CommitMessages(ctx, msg); err != nil && ctx.Err() == nil {
			// Si el commit falla, el evento puede llegar otra vez. Como los
			// handlers son idempotentes, no pasa nada.
			log.Printf("[kafka] no se confirmo el offset %d de %s: %v", msg.Offset, topic, err)
		}
	}
}

// dialer es como entra el consumidor a Kafka: con su certificado si mTLS esta
// activo. El nombre de la instancia viaja como client id, asi
// kafka-consumer-groups.sh muestra que pod tiene cada particion.
func dialer() *kafka.Dialer {
	d := &kafka.Dialer{
		ClientID:  os.Getenv("INSTANCE_ID"),
		Timeout:   10 * time.Second,
		DualStack: true,
	}
	if mtls.Activo() {
		d.TLS = mtls.ConfigCliente("")
	}
	return d
}

// processWithRetry intenta el handler varias veces, esperando un poco mas
// cada vez (0.5 s, 1 s, ...).
func processWithRetry(ctx context.Context, h Handler, msg kafka.Message, intentos int) error {
	var err error
	for i := 1; i <= intentos; i++ {
		if err = h(ctx, msg); err == nil {
			return nil
		}
		log.Printf("[kafka] intento %d/%d fallo: %v", i, intentos, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(i) * 500 * time.Millisecond):
		}
	}
	return err
}
