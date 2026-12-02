#!/usr/bin/env bash
#
# desplegar.sh — levanta todo el proyecto en Kubernetes (Minikube).
#
#   ./k8s/desplegar.sh            instala lo que falte, construye y despliega
#   ./k8s/desplegar.sh --limpio   borra el namespace antes (base de datos nueva)
#   ./k8s/desplegar.sh --borrar   borra el namespace y termina
#   ./k8s/desplegar.sh --urls     solo imprime las direcciones
#
# Pasos (cada uno se puede correr a mano, ver el README):
#   1. kubectl y minikube (los instala si faltan)
#   2. minikube start con el driver docker
#   3. construir las imagenes DENTRO de Minikube (imagePullPolicy: Never)
#   4. certificados (k8s/certs.sh) y Secrets
#   5. ConfigMaps con las configuraciones de k8s/config y los SQL de db/init
#   6. kubectl apply, en orden: datos, observabilidad, servicios, entrada
#
# Variables opcionales: MINIKUBE_MEMORIA (MB, 4096), MINIKUBE_CPUS (2 o mas).
set -euo pipefail
cd "$(dirname "$0")/.."

NS=inscripciones
ROJO='\033[0;31m'; VERDE='\033[0;32m'; AMARILLO='\033[1;33m'; AZUL='\033[0;34m'; NC='\033[0m'
paso()  { echo -e "\n${AZUL}==> $1${NC}"; }
ok()    { echo -e "  ${VERDE}[OK]${NC} $1"; }
aviso() { echo -e "  ${AMARILLO}[!]${NC} $1"; }
error() { echo -e "  ${ROJO}[ERROR]${NC} $1"; exit 1; }

[[ -f .env ]] && { set -a; . ./.env; set +a; }

urls() {
    local ip; ip=$(minikube ip 2>/dev/null || echo "<minikube ip>")
    echo ""
    echo -e "${VERDE}Listo.${NC}"
    echo "  Aplicacion:  http://$ip:30080"
    echo "  Grafana:     http://$ip:30300   (metricas y logs; de ahi se salta a las trazas)"
    echo "  Jaeger:      http://$ip:30686   (trazas)"
    echo "  Prometheus:  http://$ip:30090"
    echo ""
    echo "  Alumnos: su matricula / alumno2026      Coordinacion: ${COORDINACION_USUARIO:-coordinacion} / ${COORDINACION_PASSWORD:-coordinacion2026}"
    echo "  Pruebas:  ./k8s/pruebas_k8s.sh"
}

case "${1:-}" in
    --urls) urls; exit 0 ;;
    --borrar)
        kubectl delete namespace "$NS" --ignore-not-found
        ok "namespace $NS borrado"
        exit 0 ;;
esac

# ---------------------------------------------------------------------------
paso "1. kubectl y minikube"
case "$(uname -m)" in
    x86_64)  ARQ=amd64 ;;
    aarch64|arm64) ARQ=arm64 ;;
    *) error "arquitectura $(uname -m) no soportada" ;;
esac
command -v docker >/dev/null || error "falta Docker: corre primero ./setup.sh"
docker info >/dev/null 2>&1 || error "Docker no responde. ¿Tu usuario esta en el grupo docker? (sudo usermod -aG docker \$USER y vuelve a entrar)"

if ! command -v kubectl >/dev/null; then
    version=$(curl -fsSL https://dl.k8s.io/release/stable.txt)
    curl -fsSLo /tmp/kubectl "https://dl.k8s.io/release/$version/bin/linux/$ARQ/kubectl"
    sudo install -m 0755 /tmp/kubectl /usr/local/bin/kubectl && rm -f /tmp/kubectl
    ok "kubectl $version instalado"
else
    ok "kubectl $(kubectl version --client -o json 2>/dev/null | python3 -c 'import sys,json; print(json.load(sys.stdin)["clientVersion"]["gitVersion"])' 2>/dev/null)"
fi
if ! command -v minikube >/dev/null; then
    curl -fsSLo /tmp/minikube "https://storage.googleapis.com/minikube/releases/latest/minikube-linux-$ARQ"
    sudo install -m 0755 /tmp/minikube /usr/local/bin/minikube && rm -f /tmp/minikube
    ok "minikube instalado"
else
    ok "$(minikube version --short 2>/dev/null)"
fi

# ---------------------------------------------------------------------------
paso "2. Cluster de Minikube"
if docker ps --format '{{.Names}}' | grep -qx nginx-gateway; then
    aviso "docker compose esta corriendo: se detiene para dejarle la memoria a Kubernetes"
    docker compose stop >/dev/null 2>&1 || true
fi
if minikube status --format '{{.Host}}' 2>/dev/null | grep -q Running; then
    ok "minikube ya estaba corriendo"
else
    cpus=$(nproc); (( cpus > 4 )) && cpus=4; (( cpus < 2 )) && cpus=2
    minikube start --driver=docker --cpus="${MINIKUBE_CPUS:-$cpus}" --memory="${MINIKUBE_MEMORIA:-4096}"
    ok "minikube arrancado"
fi
kubectl get nodes

if [[ "${1:-}" == "--limpio" ]] && kubectl get namespace "$NS" >/dev/null 2>&1; then
    aviso "borrando el namespace $NS (base de datos y Kafka desde cero)"
    kubectl delete namespace "$NS" --wait=true
fi

# ---------------------------------------------------------------------------
paso "3. Imagenes (dentro de Minikube)"
# Con docker-env, el comando docker de esta terminal le habla al Docker de
# Minikube: las imagenes quedan ahi y los pods las usan sin descargarlas.
eval "$(minikube docker-env)"
for s in alumnos materias inscripciones notificaciones; do
    docker build -q -t "inscripciones/$s:k8s" "services/$s" >/dev/null
    ok "inscripciones/$s:k8s"
done
# La pagina sin URL fija: la sirve el mismo gateway que atiende la API.
docker build -q -t inscripciones/frontend:k8s --build-arg VITE_API_URL= frontend >/dev/null
ok "inscripciones/frontend:k8s"
eval "$(minikube docker-env --unset)"

# ---------------------------------------------------------------------------
paso "4. Certificados y Secrets"
./k8s/certs.sh
kubectl apply -f k8s/manifiestos/00-namespace.yaml
kubectl config set-context --current --namespace="$NS" >/dev/null

# aplicar: crea o actualiza un objeto generado con --dry-run (como en K8_Lab).
aplicar() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

C=k8s/certs
for comp in alumnos materias inscripciones notificaciones gateway frontend postgres jaeger prometheus; do
    kubectl -n "$NS" create secret generic "tls-$comp" \
        --from-file=tls.crt="$C/$comp.crt" --from-file=tls.key="$C/$comp.key" \
        --from-file=ca.crt="$C/ca.crt" --dry-run=client -o yaml | aplicar
done
for comp in kafka kafka-admin; do
    kubectl -n "$NS" create secret generic "tls-$comp" \
        --from-file=keystore.pem="$C/$comp-keystore.pem" --from-file=ca.crt="$C/ca.crt" \
        --dry-run=client -o yaml | aplicar
done
kubectl -n "$NS" create secret generic postgres-credenciales \
    --from-literal=usuario="${POSTGRES_USER:-admin}" \
    --from-literal=password="${POSTGRES_PASSWORD:-distribuido2026}" \
    --dry-run=client -o yaml | aplicar
kubectl -n "$NS" create secret generic sesiones \
    --from-literal=auth-secret="${AUTH_SECRET:-cambia-esta-clave-en-el-env}" \
    --from-literal=coordinacion-usuario="${COORDINACION_USUARIO:-coordinacion}" \
    --from-literal=coordinacion-password="${COORDINACION_PASSWORD:-coordinacion2026}" \
    --dry-run=client -o yaml | aplicar
ok "Secrets: un tls-<componente> por pieza, postgres-credenciales y sesiones"

# ---------------------------------------------------------------------------
paso "5. ConfigMaps"
K=k8s/config
configmap() { local nombre=$1; shift; kubectl -n "$NS" create configmap "$nombre" "$@" --dry-run=client -o yaml | aplicar; }
configmap postgres-init     --from-file=db/init/
configmap postgres-hba      --from-file=pg_hba.conf=$K/pg_hba.conf
configmap kafka-topicos     --from-file=crear-topicos.sh=kafka/crear-topicos.sh --from-file=$K/kafka-cliente.properties
configmap gateway-nginx     --from-file=$K/gateway-nginx.conf
configmap frontend-nginx    --from-file=$K/frontend-nginx.conf
configmap prometheus        --from-file=$K/prometheus.yml
configmap loki              --from-file=$K/loki.yaml
configmap alloy             --from-file=$K/config.alloy
configmap jaeger            --from-file=$K/jaeger.yaml
configmap grafana-fuentes   --from-file=fuentes.yaml=$K/grafana-datasources.yaml
configmap grafana-proveedor --from-file=tableros.yaml=$K/grafana-tableros.yaml
configmap grafana-tableros  --from-file=inscripciones.json=$K/grafana-tablero.json
ok "configuraciones cargadas"

# ---------------------------------------------------------------------------
paso "6. Despliegue"
M=k8s/manifiestos
esperar() { kubectl -n "$NS" rollout status "deployment/$1" --timeout="${2:-300s}"; }

# El Job de topicos no se puede modificar: se borra y se vuelve a crear
# (--if-not-exists hace que correrlo otra vez no haga daño).
kubectl -n "$NS" delete job kafka-topicos --ignore-not-found >/dev/null
kubectl apply -f $M/10-postgres.yaml -f $M/20-kafka.yaml
esperar postgres; esperar kafka
kubectl -n "$NS" wait --for=condition=complete job/kafka-topicos --timeout=300s
ok "Postgres, Kafka y sus 5 topicos"

# ¿Ya estaba desplegado? Entonces, al final, se reinician los pods para que
# tomen las imagenes y la configuracion nuevas (mismo nombre de imagen, asi
# que Kubernetes solo no se entera).
ya_estaba=$(kubectl -n "$NS" get deployment alumnos -o name 2>/dev/null || true)

kubectl apply -f $M/50-prometheus.yaml -f $M/51-loki.yaml -f $M/52-alloy.yaml \
              -f $M/53-jaeger.yaml -f $M/54-grafana.yaml

kubectl apply -f $M/30-alumnos.yaml -f $M/31-materias.yaml \
              -f $M/32-inscripciones.yaml -f $M/33-notificaciones.yaml
kubectl apply -f $M/40-frontend.yaml -f $M/41-gateway.yaml

if [[ -n "$ya_estaba" ]]; then
    kubectl -n "$NS" rollout restart deployment -l 'parte in (backend,entrada,observabilidad)' >/dev/null
    ok "pods reiniciados con las imagenes nuevas"
fi

for d in alumnos materias inscripciones notificaciones frontend gateway \
         prometheus loki alloy jaeger grafana; do
    esperar "$d" 300s >/dev/null && ok "$d"
done

kubectl -n "$NS" get pods -o wide
urls
