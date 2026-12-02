// Package mtls: TLS mutuo entre los servicios. Solo usa la biblioteca
// estandar de Go. Es el mismo archivo en cada servicio, igual que kafkax y
// auth.
//
// Sigue la idea de K8_Lab de la clase: una CA propia (k8s/certs.sh) firma un
// certificado por componente; Kubernetes los monta desde un Secret y aqui se
// cargan. Con mTLS los DOS lados presentan certificado:
//
//   - el servidor exige el certificado del cliente (RequireAndVerifyClientCert)
//     y lo valida contra la CA: sin certificado, la conexion ni se abre;
//   - el cliente valida el del servidor contra la misma CA y revisa que su
//     nombre sea el del servicio al que llama (alumnos, materias, kafka...).
//
// Con docker compose no hay certificados (TLS_CERT vacio): todo sigue en HTTP
// simple, como en las entregas anteriores.
package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Rutas por defecto: donde el Deployment monta el Secret del servicio.
const (
	rutaCert = "/etc/tls/tls.crt"
	rutaKey  = "/etc/tls/tls.key"
	rutaCA   = "/etc/tls/ca.crt"
)

func ruta(variable, defecto string) string {
	if v := os.Getenv(variable); v != "" {
		return v
	}
	return defecto
}

// Activo dice si este servicio corre con mTLS. Se enciende con MTLS=1 (lo
// pone el Deployment de Kubernetes).
func Activo() bool { return os.Getenv("MTLS") == "1" }

// Archivos regresa las rutas del certificado, la llave y la CA.
func Archivos() (cert, key, ca string) {
	return ruta("TLS_CERT", rutaCert), ruta("TLS_KEY", rutaKey), ruta("TLS_CA", rutaCA)
}

var (
	cargaUna sync.Once
	propio   tls.Certificate
	cas      *x509.CertPool
)

// cargar lee los archivos una sola vez. Si faltan, el servicio no arranca:
// es mejor fallar al inicio que quedar corriendo sin seguridad.
func cargar() {
	cargaUna.Do(func() {
		cert, key, ca := Archivos()
		var err error
		propio, err = tls.LoadX509KeyPair(cert, key)
		if err != nil {
			log.Fatalf("mtls: no se pudo cargar el certificado %s: %v", cert, err)
		}
		pem, err := os.ReadFile(ca)
		if err != nil {
			log.Fatalf("mtls: no se pudo leer la CA %s: %v", ca, err)
		}
		cas = x509.NewCertPool()
		if !cas.AppendCertsFromPEM(pem) {
			log.Fatalf("mtls: %s no contiene certificados", ca)
		}
		if x, err := x509.ParseCertificate(propio.Certificate[0]); err == nil {
			log.Printf("mtls: certificado %q cargado, vence %s", x.Subject.CommonName,
				x.NotAfter.Format("2006-01-02"))
		}
	})
}

// clientesPermitidos lee MTLS_CLIENTES ("gateway,inscripciones,prometheus").
// Vacio = cualquier certificado firmado por la CA.
func clientesPermitidos() map[string]bool {
	v := strings.TrimSpace(os.Getenv("MTLS_CLIENTES"))
	if v == "" {
		return nil
	}
	permitidos := map[string]bool{}
	for _, c := range strings.Split(v, ",") {
		permitidos[strings.TrimSpace(c)] = true
	}
	return permitidos
}

// ConfigServidor: el servidor presenta su certificado y EXIGE el del cliente.
//
// Ademas de "firmado por nuestra CA", revisa QUIEN es el cliente (el CN de su
// certificado) contra MTLS_CLIENTES. Asi, por ejemplo, materias acepta al
// gateway, a inscripciones y a prometheus, pero no a notificaciones, aunque
// su certificado tambien sea valido. Es autorizacion a nivel de transporte.
func ConfigServidor() *tls.Config {
	cargar()
	permitidos := clientesPermitidos()
	return &tls.Config{
		Certificates: []tls.Certificate{propio},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    cas,
		MinVersion:   tls.VersionTLS13,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if permitidos == nil || len(cs.PeerCertificates) == 0 {
				return nil
			}
			cn := cs.PeerCertificates[0].Subject.CommonName
			if !permitidos[cn] {
				log.Printf("mtls: se rechaza al cliente %q: no esta en MTLS_CLIENTES", cn)
				return fmt.Errorf("mtls: el cliente %q no tiene permiso", cn)
			}
			return nil
		},
	}
}

// ConfigCliente: el cliente presenta su certificado y valida el del servidor.
// servidor es el nombre que debe traer el certificado del otro lado; vacio =
// lo toma del host de la URL (http.Client lo hace solo).
func ConfigCliente(servidor string) *tls.Config {
	cargar()
	return &tls.Config{
		Certificates: []tls.Certificate{propio},
		RootCAs:      cas,
		ServerName:   servidor,
		MinVersion:   tls.VersionTLS13,
	}
}

// Transporte es el http.RoundTripper para llamar a otros servicios: con mTLS
// si esta activo, o el de siempre si no.
func Transporte() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	if Activo() {
		t.TLSClientConfig = ConfigCliente("")
	}
	return t
}

// CN regresa el nombre del cliente que se conecto (o "" sin mTLS).
func CN(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	return r.TLS.PeerCertificates[0].Subject.CommonName
}

// Servir arranca el servidor HTTP: con TLS mutuo si esta activo, simple si no.
func Servir(srv *http.Server) error {
	if !Activo() {
		return srv.ListenAndServe()
	}
	srv.TLSConfig = ConfigServidor()
	// Los archivos ya van en TLSConfig.Certificates: por eso "", "".
	return srv.ListenAndServeTLS("", "")
}

// ParametrosPostgres completa la cadena de conexion de lib/pq.
//
// Con mTLS: sslmode=verify-full revisa que el servidor sea "postgres" y este
// firmado por la CA, y el servicio manda su propio certificado (la base lo
// exige con clientcert=verify-ca en su pg_hba.conf). Sin mTLS: como antes.
func ParametrosPostgres() string {
	if !Activo() {
		return "sslmode=disable"
	}
	cert, key, ca := Archivos()
	return fmt.Sprintf("sslmode=verify-full sslrootcert=%s sslcert=%s sslkey=%s", ca, cert, key)
}

// Vence regresa cuando vence el certificado propio (para las metricas).
func Vence() time.Time {
	if !Activo() {
		return time.Time{}
	}
	cargar()
	x, err := x509.ParseCertificate(propio.Certificate[0])
	if err != nil {
		return time.Time{}
	}
	return x.NotAfter
}
