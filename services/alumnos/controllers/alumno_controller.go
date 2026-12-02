package controllers

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"inscripciones.com/alumnos/auth"
	"inscripciones.com/alumnos/connectors"
	"inscripciones.com/alumnos/models"
	"inscripciones.com/alumnos/observabilidad"
)

// sesiones cuenta los intentos de inicio de sesion (Grafana los grafica).
var sesiones = observabilidad.NuevoContador("sesiones_total",
	"Intentos de inicio de sesion.", "resultado")

// AlumnoController is the C in MVC: it parses the HTTP request, delegates to
// the model, and writes the JSON response. No business logic, no SQL.
type AlumnoController struct {
	AlumnoModel *models.AlumnoModel
	Eventos     *connectors.EventosConnector
}

// responderJSON is the "view" of this service: in an API the rendered view
// is the JSON representation.
func responderJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload)
}

// AlumnosHandler serves the collection: /alumnos
//
//	GET  /alumnos  -> la lista completa: solo coordinacion (y los servicios)
//	POST /alumnos  -> crear cuenta: publico, pide contraseña
func (c *AlumnoController) AlumnosHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if auth.ExigirRol(w, r, auth.RolCoordinacion, auth.RolServicio) == nil {
			return
		}
		alumnos, err := c.AlumnoModel.GetAll()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		responderJSON(w, http.StatusOK, alumnos)

	case http.MethodPost:
		// El cuerpo trae los datos del alumno mas su contraseña.
		var cuerpo struct {
			models.Alumno
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&cuerpo); err != nil {
			http.Error(w, "cuerpo invalido", http.StatusBadRequest)
			return
		}
		nuevo := cuerpo.Alumno
		if nuevo.Matricula == "" || nuevo.Nombre == "" {
			http.Error(w, "matricula y nombre son obligatorios", http.StatusBadRequest)
			return
		}
		if nuevo.Semestre < 1 || nuevo.Semestre > 12 {
			http.Error(w, "semestre debe estar entre 1 y 12", http.StatusBadRequest)
			return
		}

		if len(cuerpo.Password) < 6 {
			http.Error(w, "la contraseña debe tener al menos 6 caracteres", http.StatusBadRequest)
			return
		}

		alumno, err := c.AlumnoModel.Create(nuevo, cuerpo.Password)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		// El alumno ya esta guardado en la base. Si Kafka falla no se
		// deshace el registro: se avisa en el log y se responde 201 igual.
		err = c.Eventos.AlumnoRegistrado(r.Context(), alumno.Matricula, alumno.Nombre,
			alumno.Carrera, alumno.Semestre)
		if err != nil {
			log.Printf("ADVERTENCIA: alumno %s guardado, pero Kafka no confirmo el evento (puede llegar tarde o perderse): %v",
				alumno.Matricula, err)
		}
		responderJSON(w, http.StatusCreated, alumno)

	default:
		http.Error(w, "metodo no permitido", http.StatusMethodNotAllowed)
	}
}

// AlumnoHandler serves a single resource: /alumnos/A01234567
// The trailing slash in the mux pattern makes this a subtree match, so we
// pull the matricula out of the path by hand.
func (c *AlumnoController) AlumnoHandler(w http.ResponseWriter, r *http.Request) {
	matricula := strings.TrimPrefix(r.URL.Path, "/alumnos/")
	if matricula == "" {
		http.Error(w, "falta la matricula", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// Cada alumno solo ve sus propios datos.
		if auth.ExigirAlumno(w, r, matricula) == nil {
			return
		}
		alumno, err := c.AlumnoModel.GetByMatricula(matricula)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		responderJSON(w, http.StatusOK, alumno)

	default:
		http.Error(w, "metodo no permitido", http.StatusMethodNotAllowed)
	}
}

// SesionHandler: POST /sesion con {"usuario":"A01234567","password":"..."}.
// Regresa el token que el frontend manda en cada peticion. Coordinacion entra
// con el usuario y la contraseña del entorno (COORDINACION_USUARIO y
// COORDINACION_PASSWORD); cualquier otro usuario es una matricula.
func (c *AlumnoController) SesionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "metodo no permitido", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Usuario  string `json:"usuario"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		http.Error(w, "cuerpo invalido", http.StatusBadRequest)
		return
	}
	p.Usuario = strings.TrimSpace(p.Usuario)
	if p.Usuario == "" || p.Password == "" {
		http.Error(w, "usuario y contraseña son obligatorios", http.StatusBadRequest)
		return
	}

	usuarioCoord := os.Getenv("COORDINACION_USUARIO")
	if usuarioCoord == "" {
		usuarioCoord = "coordinacion"
	}
	var s auth.Sesion
	if p.Usuario == usuarioCoord {
		clave := os.Getenv("COORDINACION_PASSWORD")
		if clave == "" || subtle.ConstantTimeCompare([]byte(p.Password), []byte(clave)) != 1 {
			sesiones.Inc("fallida")
			http.Error(w, models.ErrCredenciales.Error(), http.StatusUnauthorized)
			return
		}
		s = auth.Sesion{Matricula: usuarioCoord, Nombre: "Coordinación", Rol: auth.RolCoordinacion}
	} else {
		alumno, err := c.AlumnoModel.Autenticar(p.Usuario, p.Password)
		if errors.Is(err, models.ErrCredenciales) {
			sesiones.Inc("fallida")
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s = auth.Sesion{Matricula: alumno.Matricula, Nombre: alumno.Nombre, Rol: auth.RolAlumno}
	}

	sesiones.Inc("ok")
	responderJSON(w, http.StatusOK, map[string]string{
		"token":     auth.Emitir(s, 8*time.Hour),
		"rol":       s.Rol,
		"matricula": s.Matricula,
		"nombre":    s.Nombre,
	})
}
