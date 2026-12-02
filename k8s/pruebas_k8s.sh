#!/usr/bin/env bash
#
# pruebas_k8s.sh — comprueba en el cluster lo que pide la entrega final:
#
#   1. Tres (cuatro) microservicios con 3 replicas cada uno
#   2. Balanceo entre replicas y autorreparacion
#   3. Comunicacion segura con mTLS (servicios, Postgres y Kafka)
#   4. Inicio de sesion y permisos
#   5. Kafka: la lista de espera avanza sola
#   6. Los tres pilares de la observabilidad: metricas, logs y trazas
#
# Se corre despues de ./k8s/desplegar.sh. Crea un pod "pruebas-mtls" con curl
# y dos certificados (el del gateway y el de notificaciones) para probar el
# mTLS desde adentro del cluster, y lo borra al final.
set -uo pipefail
cd "$(dirname "$0")/.."
[[ -f .env ]] && { set -a; . ./.env; set +a; }

NS=inscripciones
kubectl get namespace "$NS" >/dev/null 2>&1 || {
    echo "El sistema no esta desplegado: primero corre ./k8s/desplegar.sh y espera a que termine sin errores."
    exit 1
}
IP=$(minikube ip)
GW="http://$IP:30080"

ROJO='\033[0;31m'; VERDE='\033[0;32m'; AZUL='\033[0;34m'; GRIS='\033[0;90m'; NC='\033[0m'
PASAN=0; FALLAN=0
titulo() { echo -e "\n${AZUL}########## $1 ##########${NC}"; }
pasa()   { echo -e "  ${VERDE}[PASA]${NC} $1"; PASAN=$((PASAN + 1)); }
falla()  { echo -e "  ${ROJO}[FALLA]${NC} $1"; FALLAN=$((FALLAN + 1)); }
nota()   { echo -e "  ${GRIS}$1${NC}"; }
k()      { kubectl -n "$NS" "$@"; }
json()   { python3 -c "import sys,json; d=json.load(sys.stdin); print($1)"; }
enpod()  { k exec pruebas-mtls -- "$@"; }
codigo() { curl -s -o /dev/null -w "%{http_code}" "$@"; }
sesion() {
    curl -s -X POST "$GW/sesion" -H "Content-Type: application/json" \
        -d "{\"usuario\":\"$1\",\"password\":\"$2\"}" | json "d.get('token','')" 2>/dev/null
}

# ---------------------------------------------------------------------------
nota "Preparando el pod de pruebas (curl + certificados)..."
k delete pod pruebas-mtls --ignore-not-found --wait >/dev/null
k apply -f - >/dev/null << 'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: pruebas-mtls
  labels: {app: pruebas-mtls}
spec:
  enableServiceLinks: false
  containers:
    - name: curl
      image: curlimages/curl:8.11.1
      command: ["sleep", "3600"]
      volumeMounts:
        - {name: gateway, mountPath: /certs/gateway}
        - {name: notificaciones, mountPath: /certs/notificaciones}
  volumes:
    - {name: gateway, secret: {secretName: tls-gateway}}
    - {name: notificaciones, secret: {secretName: tls-notificaciones}}
EOF
k wait --for=condition=Ready pod/pruebas-mtls --timeout=180s >/dev/null || { echo "el pod de pruebas no arranco"; exit 1; }
trap 'k delete pod pruebas-mtls --ignore-not-found --wait=false >/dev/null' EXIT

COORD=$(sesion "${COORDINACION_USUARIO:-coordinacion}" "${COORDINACION_PASSWORD:-coordinacion2026}")
[[ -n "$COORD" ]] || { echo "No se pudo iniciar sesion como coordinacion en $GW"; exit 1; }
AUTH="Authorization: Bearer $COORD"

# ---------------------------------------------------------------------------
titulo "1. Microservicios con 3 replicas"
for s in alumnos materias inscripciones notificaciones; do
    listos=$(k get deployment "$s" -o jsonpath='{.status.readyReplicas}')
    if [[ "$listos" == 3 ]]; then pasa "$s: 3 de 3 pods listos"; else falla "$s: ${listos:-0} de 3 pods listos"; fi
done
nota "\$ kubectl get replicasets -n $NS -l parte=backend"
k get replicasets -l parte=backend | sed 's/^/    /'

# ---------------------------------------------------------------------------
titulo "2. Balanceo y autorreparacion"
nota "12 peticiones a GET /materias por el gateway; X-Instance-Id dice que pod contesto:"
for _ in $(seq 1 12); do
    curl -s -D - -o /dev/null "$GW/materias" | grep -i '^x-instance-id' | awk '{print $2}' | tr -d '\r'
done | sort | uniq -c | sed 's/^/    /' | tee /tmp/reparto.txt
distintos=$(wc -l < /tmp/reparto.txt)
if (( distintos >= 2 )); then pasa "las peticiones se repartieron entre $distintos pods de materias"; else falla "todas las contesto el mismo pod"; fi

victima=$(k get pods -l app=materias -o jsonpath='{.items[0].metadata.name}')
nota "\$ kubectl delete pod $victima   (se borra un pod de materias a proposito)"
k delete pod "$victima" --wait=false >/dev/null
bien=0
for _ in $(seq 1 10); do [[ "$(codigo "$GW/materias")" == 200 ]] && bien=$((bien + 1)); sleep 0.3; done
if (( bien == 10 )); then pasa "mientras se recreaba, las 10 peticiones contestaron 200"; else falla "solo $bien de 10 peticiones contestaron 200"; fi
for _ in $(seq 1 60); do [[ "$(k get deployment materias -o jsonpath='{.status.readyReplicas}')" == 3 ]] && break; sleep 2; done
if [[ "$(k get deployment materias -o jsonpath='{.status.readyReplicas}')" == 3 ]]; then
    pasa "el ReplicaSet creo otro pod: materias vuelve a tener 3"
else
    falla "materias no volvio a 3 pods"
fi

# ---------------------------------------------------------------------------
titulo "3. mTLS"
CA=/certs/gateway/ca.crt
r=$(enpod curl -s -o /dev/null -w '%{http_code}' --cacert $CA https://materias:8443/materias 2>&1); e=$?
if [[ "$r" == 000 ]]; then pasa "sin certificado: materias corta la conexion (curl exit $e)"; else falla "sin certificado contesto $r"; fi
r=$(enpod curl -s -o /dev/null -w '%{http_code}' --cacert $CA \
    --cert /certs/notificaciones/tls.crt --key /certs/notificaciones/tls.key https://materias:8443/materias 2>&1)
if [[ "$r" == 000 ]]; then pasa "con el certificado de notificaciones: rechazado (no esta en MTLS_CLIENTES de materias)"; else falla "con el certificado de notificaciones contesto $r"; fi
r=$(enpod curl -s -o /dev/null -w '%{http_code}' --cacert $CA \
    --cert /certs/gateway/tls.crt --key /certs/gateway/tls.key https://materias:8443/materias 2>&1)
if [[ "$r" == 200 ]]; then pasa "con el certificado del gateway: 200"; else falla "con el certificado del gateway contesto $r"; fi
r=$(enpod curl -s -m 5 http://materias:8443/materias 2>&1)
if [[ "$r" == *"HTTPS server"* ]]; then pasa "HTTP sin cifrar: \"$r\""; else falla "HTTP sin cifrar contesto: $r"; fi
r=$(enpod curl -sv -m 5 --cacert $CA https://kafka:9093 2>&1)
if [[ "$r" == *"certificate required"* ]]; then pasa "Kafka sin certificado: alerta TLS \"certificate required\""; else falla "Kafka sin certificado no se quejo"; fi

U="${POSTGRES_USER:-admin}"
r=$(k exec deploy/postgres -- psql "host=127.0.0.1 user=$U dbname=alumnos_db sslmode=disable" -c "select 1" 2>&1)
if [[ "$r" == *"no pg_hba.conf entry"* ]]; then pasa "Postgres sin TLS: rechazado por pg_hba.conf"; else falla "Postgres sin TLS: $r"; fi
nota "Conexiones a Postgres ahora mismo (pg_stat_ssl): todas con TLS y con el certificado de cada servicio"
k exec deploy/postgres -- psql -U "$U" -d postgres -At -F ' | ' -c \
    "select a.datname, s.version, s.client_dn, count(*) from pg_stat_ssl s join pg_stat_activity a using (pid)
     where a.client_addr is not null group by 1,2,3 order by 1" | sed 's/^/    /'
sin_tls=$(k exec deploy/postgres -- psql -U "$U" -d postgres -At -c \
    "select count(*) from pg_stat_ssl s join pg_stat_activity a using (pid) where not s.ssl and a.client_addr is not null")
if [[ "$sin_tls" == 0 ]]; then pasa "ninguna conexion por red sin TLS"; else falla "$sin_tls conexiones sin TLS"; fi

# ---------------------------------------------------------------------------
titulo "4. Inicio de sesion y permisos"
ANA=$(sesion A01234567 alumno2026)
[[ "$(codigo -X POST "$GW/sesion" -d '{"usuario":"A01234567","password":"otra"}')" == 401 ]] && pasa "contraseña equivocada: 401" || falla "contraseña equivocada no dio 401"
[[ "$(codigo "$GW/inscripciones?matricula=A01234567")" == 401 ]] && pasa "sin sesion: 401" || falla "sin sesion no dio 401"
[[ "$(codigo -H "Authorization: Bearer $ANA" "$GW/inscripciones?matricula=A01234567")" == 200 ]] && pasa "Ana ve lo suyo: 200" || falla "Ana no pudo ver lo suyo"
[[ "$(codigo -H "Authorization: Bearer $ANA" "$GW/inscripciones?matricula=A01234568")" == 403 ]] && pasa "Ana pide lo de Bruno: 403" || falla "Ana pudo ver lo de Bruno"
[[ "$(codigo -H "Authorization: Bearer ${ANA}x" "$GW/inscripciones?matricula=A01234567")" == 401 ]] && pasa "token alterado: 401" || falla "el token alterado paso"

# ---------------------------------------------------------------------------
titulo "5. Kafka: la lista de espera avanza sola"
# Grupo de simulacro (10 lugares): se llena con 10 alumnos nuevos, un onceavo
# se forma, uno se da de baja y el onceavo debe entrar solo.
GRUPO=$(curl -s "$GW/materias/SIM100" | json "d['grupos'][0]['id']" 2>/dev/null)
P="K$(date +%s)"
for i in $(seq -w 1 11); do
    curl -s -o /dev/null -X POST "$GW/alumnos" -H "Content-Type: application/json" \
        -d "{\"matricula\":\"$P-$i\",\"nombre\":\"Prueba K8s $i\",\"carrera\":\"Ingeniería en Sistemas\",\"semestre\":1,\"password\":\"alumno2026\"}"
done
for i in $(seq -w 1 10); do
    curl -s -o /dev/null -H "$AUTH" -X POST "$GW/inscripciones" -d "{\"matricula\":\"$P-$i\",\"grupo_id\":$GRUPO}"
done
r=$(codigo -H "$AUTH" -X POST "$GW/lista-espera" -d "{\"matricula\":\"$P-11\",\"grupo_id\":$GRUPO}")
[[ "$r" == 201 ]] && pasa "$P-11 se formo en la lista de espera de SIM100-01" || falla "no se pudo formar ($r)"
TRAZA=$(curl -s -D - -o /dev/null -H "$AUTH" -X DELETE "$GW/inscripciones/$P-01/$GRUPO" | grep -i '^x-trace-id' | awk '{print $2}' | tr -d '\r')
nota "$P-01 se da de baja (traza $TRAZA)"
dentro=0
for _ in $(seq 1 20); do
    [[ "$(curl -s -H "$AUTH" "$GW/inscripciones?matricula=$P-11" | json "len(d)" 2>/dev/null)" == 1 ]] && { dentro=1; break; }
    sleep 1
done
if (( dentro )); then pasa "$P-11 quedo inscrito solo: baja -> Kafka -> materias -> Kafka -> inscripciones"; else falla "$P-11 no entro"; fi
for i in $(seq -w 2 11); do curl -s -o /dev/null -H "$AUTH" -X DELETE "$GW/inscripciones/$P-$i/$GRUPO"; done
nota "(se dejo el grupo vacio otra vez)"

# ---------------------------------------------------------------------------
titulo "6. Observabilidad: metricas, logs y trazas"
sleep 16   # un ciclo de Prometheus y el lote de Alloy
r=$(enpod curl -s -G http://prometheus:9090/api/v1/query --data-urlencode 'query=count(up{job=~"alumnos|materias|inscripciones|notificaciones"} == 1)' | json "d['data']['result'][0]['value'][1]" 2>/dev/null)
if [[ "$r" == 12 ]]; then pasa "METRICAS: Prometheus lee /metrics de los 12 pods (con mTLS)"; else falla "Prometheus ve ${r:-0} de 12 pods"; fi
r=$(enpod curl -s -G http://prometheus:9090/api/v1/query --data-urlencode 'query=sum(inscripciones_creadas_total)' | json "d['data']['result'][0]['value'][1]" 2>/dev/null)
[[ -n "$r" ]] && pasa "metrica de negocio inscripciones_creadas_total = $r" || falla "no hay inscripciones_creadas_total"

r=$(enpod curl -s -G http://loki:3100/loki/api/v1/query_range --data-urlencode "query={namespace=\"$NS\"} |= \"$TRAZA\"" --data-urlencode 'limit=200' \
    | json "sorted({s['stream'].get('app','?') for s in d['data']['result']})" 2>/dev/null)
if [[ "$r" == *materias* && "$r" == *inscripciones* ]]; then pasa "LOGS: en Loki, las lineas con ese trace_id vienen de $r"; else falla "Loki no tiene logs de la traza ($r)"; fi

enpod curl -s "http://jaeger:16686/api/traces/$TRAZA" > /tmp/traza.json
r=$(json "sorted({d['data'][0]['processes'][s['processID']]['serviceName'] for s in d['data'][0]['spans']})" < /tmp/traza.json 2>/dev/null)
if [[ "$r" == *alumnos* && "$r" == *materias* && "$r" == *notificaciones* ]]; then
    pasa "TRAZAS: una sola traza cruza $r"
    python3 - /tmp/traza.json << 'PY'
import json, sys
t = json.load(open(sys.argv[1]))['data'][0]
spans = {s['spanID']: s for s in t['spans']}
def nivel(s):
    n = 0
    while s['references'] and s['references'][0]['spanID'] in spans:
        s = spans[s['references'][0]['spanID']]; n += 1
    return n
for s in sorted(t['spans'], key=lambda s: s['startTime']):
    print('      ' + '  ' * nivel(s) + t['processes'][s['processID']]['serviceName'] + ': ' + s['operationName'])
PY
else
    falla "Jaeger no tiene la traza completa ($r)"
fi

echo ""
echo "  Para verlo en pantalla:"
echo "    Traza:    http://$IP:30686/trace/$TRAZA"
echo "    Grafana:  http://$IP:30300"
echo ""
if (( FALLAN == 0 )); then
    echo -e "${VERDE}Todo en orden: $PASAN comprobaciones pasaron.${NC}"
else
    echo -e "${ROJO}$FALLAN fallaron${NC}, $PASAN pasaron."
fi
(( FALLAN == 0 ))
