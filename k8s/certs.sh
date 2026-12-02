#!/usr/bin/env bash
#
# certs.sh — la CA del proyecto y un certificado por componente, para el
# TLS mutuo (mTLS) dentro del cluster. Es la misma idea que K8_Lab/certs.sh
# de la clase, con un certificado para cada pieza en lugar de uno para el
# servidor y otro para el cliente: aqui casi todos son las dos cosas (alumnos
# atiende al gateway y tambien llama a Kafka y a Postgres).
#
#   ./k8s/certs.sh            crea lo que falte en k8s/certs/
#   ./k8s/certs.sh --nuevos   borra k8s/certs/ y los crea otra vez
#
# Cada certificado lleva:
#   CN  = el nombre del componente ("alumnos"). Los servicios lo revisan para
#         saber QUIEN se conecta (MTLS_CLIENTES).
#   SAN = los nombres DNS con que lo buscan los demas: "alumnos" y
#         "alumnos.inscripciones.svc.cluster.local". El cliente revisa que el
#         servidor sea quien dice ser comparando contra estos nombres.
#   serverAuth y clientAuth: sirve para atender y para llamar.
#
# Las llaves nunca se suben a git (k8s/certs/ esta en .gitignore).
set -euo pipefail
cd "$(dirname "$0")"

DIR=certs
NS="${NS:-inscripciones}"
DIAS=365

if [[ "${1:-}" == "--nuevos" && -d "$DIR" ]]; then
    rm -rf -- "$DIR"
fi
mkdir -p "$DIR"

# 1. La autoridad certificadora (CA): firma todos los demas.
if [[ ! -f "$DIR/ca.key" ]]; then
    openssl genrsa -out "$DIR/ca.key" 4096 2>/dev/null
    openssl req -new -x509 -days 3650 -key "$DIR/ca.key" -out "$DIR/ca.crt" \
        -subj "/O=Inscripciones UP/CN=CA del proyecto de inscripciones"
    echo "  CA creada"
fi

# emitir NOMBRE [NOMBRES DNS EXTRA...]
emitir() {
    local nombre=$1; shift
    [[ -f "$DIR/$nombre.crt" ]] && return 0
    local sans="DNS:$nombre,DNS:$nombre.$NS,DNS:$nombre.$NS.svc,DNS:$nombre.$NS.svc.cluster.local"
    for extra in "$@"; do sans="$sans,$extra"; done

    openssl genrsa -out "$DIR/$nombre.key" 2048 2>/dev/null
    openssl req -new -key "$DIR/$nombre.key" -out "$DIR/$nombre.csr" \
        -subj "/O=Inscripciones UP/CN=$nombre"
    openssl x509 -req -days "$DIAS" -in "$DIR/$nombre.csr" \
        -CA "$DIR/ca.crt" -CAkey "$DIR/ca.key" -CAcreateserial \
        -out "$DIR/$nombre.crt" 2>/dev/null \
        -extfile <(printf '%s\n' \
            "subjectAltName=$sans" \
            "extendedKeyUsage=serverAuth,clientAuth" \
            "keyUsage=critical,digitalSignature,keyEncipherment" \
            "basicConstraints=critical,CA:FALSE")
    rm -f "$DIR/$nombre.csr"
    echo "  certificado de $nombre"
}

# Servicios de Go
for s in alumnos materias inscripciones notificaciones; do
    emitir "$s" "DNS:localhost" "IP:127.0.0.1"
done
# Entrada (nginx), pagina web e infraestructura
emitir gateway
emitir frontend
emitir postgres
emitir kafka "DNS:localhost" "IP:127.0.0.1"
emitir jaeger
emitir prometheus
# Cliente de un solo uso: el Job que crea los topicos de Kafka
emitir kafka-admin

# Kafka lee la llave y el certificado de un solo archivo PEM.
for k in kafka kafka-admin; do
    cat "$DIR/$k.key" "$DIR/$k.crt" > "$DIR/$k-keystore.pem"
done

rm -f "$DIR/ca.srl"
chmod 600 "$DIR"/*.key "$DIR"/*-keystore.pem
echo "Certificados en k8s/$DIR (CA: $(openssl x509 -in "$DIR/ca.crt" -noout -enddate | cut -d= -f2))"
