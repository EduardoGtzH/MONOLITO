// Package auth: quien hace cada peticion y que puede hacer. Solo usa la
// biblioteca estandar de Go. Es el mismo archivo en cada servicio, igual que
// kafkax y consul.go.
//
// Al iniciar sesion, el servicio de alumnos entrega un token: los datos del
// usuario (matricula, rol, vencimiento) en JSON, mas una firma HMAC-SHA256
// hecha con una clave que solo conocen los servicios (AUTH_SECRET). Cada
// servicio puede comprobar la firma por su cuenta, sin preguntarle a nadie:
// si alguien cambia la matricula dentro del token, la firma ya no coincide.
//
// mTLS y este token son dos capas distintas: mTLS dice QUE SERVICIO abrio la
// conexion (el gateway, inscripciones...); el token dice A NOMBRE DE QUIEN
// se pide (Ana, coordinacion o un servicio).
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Roles. El alumno solo puede ver y mover lo suyo; coordinacion puede todo;
// servicio es otro microservicio llamando por dentro (por ejemplo,
// inscripciones apartando un lugar en materias).
const (
	RolAlumno       = "alumno"
	RolCoordinacion = "coordinacion"
	RolServicio     = "servicio"
)

var (
	ErrSinToken      = errors.New("inicia sesion para continuar")
	ErrTokenInvalido = errors.New("la sesion no es valida o ya vencio: inicia sesion otra vez")
	ErrSinPermiso    = errors.New("no tienes permiso para ver o cambiar esto")
)

// Sesion son los datos que viajan dentro del token.
type Sesion struct {
	Matricula string `json:"sub"`
	Nombre    string `json:"nombre,omitempty"`
	Rol       string `json:"rol"`
	Expira    int64  `json:"exp"`
}

var (
	claveUna sync.Once
	clave    []byte
)

// secreto lee AUTH_SECRET una sola vez. Todos los servicios deben tener la
// misma: con ella se firman y se comprueban los tokens.
func secreto() []byte {
	claveUna.Do(func() {
		v := os.Getenv("AUTH_SECRET")
		if v == "" {
			v = "secreto-de-desarrollo"
			log.Println("ADVERTENCIA: AUTH_SECRET vacio, se usa una clave de desarrollo")
		}
		clave = []byte(v)
	})
	return clave
}

func firmar(datos string) string {
	m := hmac.New(sha256.New, secreto())
	m.Write([]byte(datos))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Emitir crea un token para la sesion, valido por la duracion indicada.
func Emitir(s Sesion, duracion time.Duration) string {
	s.Expira = time.Now().Add(duracion).Unix()
	cuerpo, _ := json.Marshal(s)
	datos := base64.RawURLEncoding.EncodeToString(cuerpo)
	return datos + "." + firmar(datos)
}

// Verificar comprueba la firma y el vencimiento, y regresa la sesion.
func Verificar(token string) (*Sesion, error) {
	partes := strings.Split(token, ".")
	if len(partes) != 2 {
		return nil, ErrTokenInvalido
	}
	// hmac.Equal compara en tiempo constante: no deja adivinar la firma
	// midiendo cuanto tarda la comparacion.
	if !hmac.Equal([]byte(firmar(partes[0])), []byte(partes[1])) {
		return nil, ErrTokenInvalido
	}
	cuerpo, err := base64.RawURLEncoding.DecodeString(partes[0])
	if err != nil {
		return nil, ErrTokenInvalido
	}
	var s Sesion
	if err := json.Unmarshal(cuerpo, &s); err != nil {
		return nil, ErrTokenInvalido
	}
	if time.Now().Unix() > s.Expira {
		return nil, ErrTokenInvalido
	}
	return &s, nil
}

// DeLaPeticion lee el header "Authorization: Bearer <token>".
func DeLaPeticion(r *http.Request) (*Sesion, error) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return nil, ErrSinToken
	}
	return Verificar(strings.TrimPrefix(h, "Bearer "))
}

// PuedeActuarPor: el alumno sobre si mismo; coordinacion y servicio sobre
// cualquiera.
func (s *Sesion) PuedeActuarPor(matricula string) bool {
	return s.Rol == RolCoordinacion || s.Rol == RolServicio ||
		(s.Rol == RolAlumno && s.Matricula == matricula)
}

// ExigirAlumno deja pasar al dueño de la matricula, a coordinacion y a los
// servicios. Si no, contesta 401 (sin sesion) o 403 (otro alumno) y regresa
// nil: el handler solo tiene que hacer `if auth.ExigirAlumno(...) == nil { return }`.
func ExigirAlumno(w http.ResponseWriter, r *http.Request, matricula string) *Sesion {
	s, err := DeLaPeticion(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return nil
	}
	if !s.PuedeActuarPor(matricula) {
		http.Error(w, ErrSinPermiso.Error(), http.StatusForbidden)
		return nil
	}
	return s
}

// ExigirRol deja pasar solo a los roles indicados.
func ExigirRol(w http.ResponseWriter, r *http.Request, roles ...string) *Sesion {
	s, err := DeLaPeticion(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return nil
	}
	for _, rol := range roles {
		if s.Rol == rol {
			return s
		}
	}
	http.Error(w, ErrSinPermiso.Error(), http.StatusForbidden)
	return nil
}

var (
	muServicio    sync.Mutex
	tokenServicio string
	venceServicio time.Time
)

// TokenServicio es el token con el que un servicio se identifica cuando
// llama a otro por dentro. Se renueva solo antes de vencer.
func TokenServicio(nombre string) string {
	muServicio.Lock()
	defer muServicio.Unlock()
	if time.Until(venceServicio) < 10*time.Minute {
		tokenServicio = Emitir(Sesion{Matricula: nombre, Rol: RolServicio}, time.Hour)
		venceServicio = time.Now().Add(time.Hour)
	}
	return tokenServicio
}

// ------------------------------------------------------------ contraseñas

// Las contraseñas no se guardan: se guarda un hash PBKDF2-HMAC-SHA256 con
// sal aleatoria y muchas iteraciones, para que adivinarlas por fuerza bruta
// sea lento. Formato: pbkdf2_sha256$iteraciones$sal$hash (sal y hash en hex).
const iteraciones = 60000

// pbkdf2 es el algoritmo del RFC 8018. Go lo trae en la biblioteca estandar
// a partir de la version 1.24; el proyecto usa 1.22, asi que va aqui.
func pbkdf2(password, sal []byte, iter, largo int) []byte {
	prf := hmac.New(sha256.New, password)
	bloques := (largo + prf.Size() - 1) / prf.Size()
	salida := make([]byte, 0, bloques*prf.Size())
	numero := make([]byte, 4)
	for b := 1; b <= bloques; b++ {
		prf.Reset()
		prf.Write(sal)
		binary.BigEndian.PutUint32(numero, uint32(b))
		prf.Write(numero)
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range t {
				t[i] ^= u[i]
			}
		}
		salida = append(salida, t...)
	}
	return salida[:largo]
}

// HashPassword genera el hash que se guarda en la base.
func HashPassword(password string) string {
	sal := make([]byte, 16)
	rand.Read(sal)
	h := pbkdf2([]byte(password), sal, iteraciones, 32)
	return fmt.Sprintf("pbkdf2_sha256$%d$%s$%s", iteraciones, hex.EncodeToString(sal), hex.EncodeToString(h))
}

// PasswordCorrecta compara una contraseña contra el hash guardado.
func PasswordCorrecta(password, guardado string) bool {
	p := strings.Split(guardado, "$")
	if len(p) != 4 || p[0] != "pbkdf2_sha256" {
		return false
	}
	iter, err1 := strconv.Atoi(p[1])
	sal, err2 := hex.DecodeString(p[2])
	esperado, err3 := hex.DecodeString(p[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	h := pbkdf2([]byte(password), sal, iter, len(esperado))
	return subtle.ConstantTimeCompare(h, esperado) == 1
}
