package main

import (
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"inscripciones.com/alumnos/connectors"
	"inscripciones.com/alumnos/controllers"
	"inscripciones.com/alumnos/kafkax"
	"inscripciones.com/alumnos/models"
	"inscripciones.com/alumnos/mtls"
	"inscripciones.com/alumnos/observabilidad"

	_ "github.com/lib/pq"
)

// instanceID identifies which container answered a request. Set via the
// INSTANCE_ID env var in docker-compose.yml so the load balancer's work
// is visible from the client side.
var instanceID = "alumnos-desconocido"

// withInstanceHeader tags every response with X-Instance-Id.
func withInstanceHeader(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Instance-Id", instanceID)
		next(w, r)
	}
}

// heartbeatHandler is polled by the middleware every few seconds. If this
// stops answering 200, the middleware marks the instance unhealthy and the
// load balancer stops routing to it.
func heartbeatHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("alumnos alive: " + instanceID))
}

// conectarDB retries the connection because the service container can start
// before Postgres finishes its init scripts.
func conectarDB(connStr string) *sql.DB {
	for intento := 1; intento <= 15; intento++ {
		db, err := sql.Open("postgres", connStr)
		if err == nil {
			if err = db.Ping(); err == nil {
				log.Println("conectado a la base de datos")
				return db
			}
			db.Close()
		}
		log.Printf("base de datos no lista (intento %d/15): %v", intento, err)
		time.Sleep(2 * time.Second)
	}
	log.Fatal("no se pudo conectar a la base de datos")
	return nil
}

func main() {
	if v := os.Getenv("INSTANCE_ID"); v != "" {
		instanceID = v
	}
	// Logs en JSON, metricas y trazas (ver el paquete observabilidad).
	observabilidad.Iniciar("alumnos", instanceID, mtls.Transporte())

	connStr := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s %s",
		os.Getenv("DB_HOST"), os.Getenv("DB_PORT"), os.Getenv("DB_USER"),
		os.Getenv("DB_PASSWORD"), os.Getenv("DB_NAME"), mtls.ParametrosPostgres())

	db := conectarDB(connStr)
	defer db.Close()

	// Productor de Kafka. defer Close: al apagar, manda lo pendiente.
	eventos := connectors.NewEventosConnector(kafkax.Brokers())
	defer eventos.Close()
	log.Printf("publicando eventos en kafka %v", kafkax.Brokers())

	// Wire up the MVC components.
	alumnoModel := &models.AlumnoModel{DB: db}
	alumnoController := &controllers.AlumnoController{
		AlumnoModel: alumnoModel,
		Eventos:     eventos,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/alumnos", observabilidad.Envolver("/alumnos", alumnoController.AlumnosHandler))
	mux.HandleFunc("/alumnos/", observabilidad.Envolver("/alumnos/", alumnoController.AlumnoHandler))
	mux.HandleFunc("/sesion", observabilidad.Envolver("/sesion", alumnoController.SesionHandler))
	mux.HandleFunc("/heartbeat", withInstanceHeader(heartbeatHandler))
	mux.HandleFunc("/metrics", observabilidad.MetricasHandler)

	// El registro en Consul, el apagado limpio y el servidor viven en
	// consul.go para que todo lo relacionado con discovery este junto.
	servirConRegistro(mux)
}
