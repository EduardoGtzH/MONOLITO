#!/usr/bin/env bash
#
# pruebas.sh — verificación del sistema, escenario por escenario.
# No es una demo guiada: son comprobaciones reproducibles.
# El profesor puede correr esto, o probar a mano con los endpoints
# documentados en el README.
set -uo pipefail
cd "$(dirname "$0")"
[[ -f .env ]] && { set -a; . ./.env; set +a; }

AZUL='\033[0;34m'; VERDE='\033[0;32m'; AMARILLO='\033[1;33m'; NC='\033[0m'
NGINX="http://localhost:8000"    # puerta principal
GOLB="http://localhost:8001"     # load balancer de Go, para comparar
MW="http://localhost:8600"       # middleware

titulo() { echo -e "\n${AZUL}########## $1 ##########${NC}\n"; }
pausa()  { echo -e "\n${AMARILLO}[Enter para continuar]${NC}"; read -r; }

# sesion USUARIO CONTRASEÑA -> token. Casi todas las rutas piden sesion; las
# pruebas de balanceo y validaciones entran como coordinacion.
sesion() {
    curl -s -X POST "$NGINX/sesion" -H "Content-Type: application/json" \
        -d "{\"usuario\":\"$1\",\"password\":\"$2\"}" \
        | python3 -c "import sys,json; print(json.load(sys.stdin)['token'])" 2>/dev/null
}
COORD=$(sesion "${COORDINACION_USUARIO:-coordinacion}" "${COORDINACION_PASSWORD:-coordinacion2026}")
if [[ -z "$COORD" ]]; then
    echo "No se pudo iniciar sesion como coordinacion. ¿Esta levantado el sistema? Revisa COORDINACION_PASSWORD en .env"
    exit 1
fi
AUTH="Authorization: Bearer $COORD"

# El ancla ^ es necesaria: sin ella el grep también atrapa la línea
# Access-Control-Expose-Headers, que menciona X-Instance-Id como valor.
instancia() {
    curl -s -D - -o /dev/null -H "$AUTH" "$1" | grep -i "^x-instance-id" | tr -d '\r'
}

titulo "1. Registro de servicios (middleware)"
curl -s "$MW/status" | python3 -m json.tool
pausa

titulo "2. Round robin por nginx en alumnos"
echo "Nueve peticiones consecutivas al :8000"
for i in $(seq 1 9); do instancia "$NGINX/alumnos"; done
pausa

titulo "3. Pools independientes"
echo "--- materias, su propio cursor ---"
for i in $(seq 1 6); do instancia "$NGINX/materias"; done
echo "--- /grupos cae en el mismo pool que /materias ---"
instancia "$NGINX/grupos/3"
echo "--- inscripciones, otro cursor más ---"
for i in $(seq 1 3); do instancia "$NGINX/inscripciones?matricula=A01234567"; done
pausa

titulo "4. Las dos implementaciones, lado a lado"
echo "--- nginx (:8000), round robin declarativo en 30 lineas de config ---"
for i in $(seq 1 6); do instancia "$NGINX/alumnos"; done
echo ""
echo "--- Go (:8001), round robin con atomic.AddUint64 ---"
for i in $(seq 1 6); do instancia "$GOLB/alumnos"; done
pausa

titulo "5. Chequeo pasivo contra chequeo activo"
echo "Apagando materias-2..."
docker compose stop materias-2 > /dev/null 2>&1
sleep 7

echo ""
echo "--- Por nginx: chequeo PASIVO. No sondea, espera a fallar. ---"
echo "Codigos de las proximas 6 peticiones:"
for i in $(seq 1 6); do curl -s -o /dev/null -w "%{http_code} " "$NGINX/materias"; done
echo ""
echo "(uno o dos 502 antes de que max_fails lo saque de rotacion)"

echo ""
echo "--- Por Go: chequeo ACTIVO. El middleware ya lo sabia. ---"
for i in $(seq 1 6); do curl -s -o /dev/null -w "%{http_code} " "$GOLB/materias"; done
echo ""
echo "(seis 200: la instancia caida nunca entro a la lista)"

echo ""
echo "Como lo ve el middleware:"
curl -s "$MW/status" | python3 -m json.tool | grep -A3 "materias-2"
pausa

titulo "6. Recuperación automática"
docker compose start materias-2 > /dev/null 2>&1
echo "Esperando al siguiente ciclo de heartbeat..."
sleep 10
for i in $(seq 1 6); do instancia "$GOLB/materias"; done
echo "(materias-2 vuelve al ciclo sin reiniciar nada)"
pausa

titulo "7. El middleware no está en el camino crítico"
docker compose stop middleware > /dev/null 2>&1
echo "Middleware apagado."
echo "nginx no lo usaba nunca (upstreams estaticos):"
curl -s -o /dev/null -w "  nginx  -> %{http_code}\n" -H "$AUTH" "$NGINX/alumnos"
echo "El load balancer de Go sirve su cache de instancias sanas:"
curl -s -o /dev/null -w "  Go     -> %{http_code}\n" -H "$AUTH" "$GOLB/alumnos"
docker compose start middleware > /dev/null 2>&1
sleep 3
pausa

titulo "8. Cadena de validaciones"
echo "--- Inscripción válida ---"
curl -s -X POST "$NGINX/inscripciones" -H "Content-Type: application/json" -H "$AUTH" \
  -d '{"matricula":"A01234569","grupo_id":6}' | python3 -m json.tool

echo -e "\n--- Alumno inexistente (404) ---"
curl -s -w "\nstatus: %{http_code}\n" -X POST "$NGINX/inscripciones" -H "$AUTH" \
  -H "Content-Type: application/json" -d '{"matricula":"A00000000","grupo_id":3}'

echo -e "\n--- Ya inscrito (409) ---"
curl -s -w "\nstatus: %{http_code}\n" -X POST "$NGINX/inscripciones" -H "$AUTH" \
  -H "Content-Type: application/json" -d '{"matricula":"A01234569","grupo_id":6}'

echo -e "\n--- Sin cupo (409) ---"
curl -s -w "\nstatus: %{http_code}\n" -X POST "$NGINX/inscripciones" -H "$AUTH" \
  -H "Content-Type: application/json" -d '{"matricula":"A01234568","grupo_id":4}'
pausa

titulo "9. El tráfico entre servicios también pasa por nginx"
echo "Una sola peticion del cliente genera varias por el gateway."
curl -s -o /dev/null -X POST "$NGINX/inscripciones" -H "$AUTH" \
  -H "Content-Type: application/json" \
  -d '{"matricula":"A01234570","grupo_id":1}'
sleep 1
echo ""
docker compose logs --tail 6 nginx-gateway 2>/dev/null | grep -E "GET|POST"
echo ""
echo "Las lineas con Go-http-client vienen de inscripciones, no del cliente."
pausa

titulo "10. Concurrencia: 10 peticiones al último lugar"
echo "El grupo 4 esta lleno (2 de 2). Ninguna debe pasar:"
for i in $(seq 1 10); do
  curl -s -o /dev/null -w "%{http_code} " -H "$AUTH" -X POST "$NGINX/grupos/4/apartar" &
done
wait
echo -e "\n\nTodos 409, gracias al SELECT ... FOR UPDATE en materias-service."
pausa

titulo "11. Registro dinámico en el middleware"
curl -s -X POST "$MW/register" -H "Content-Type: application/json" \
  -d '{"servicio":"alumnos","url":"http://alumnos-1:8080","prefijos":["/alumnos"]}' \
  | python3 -m json.tool
echo ""
echo "Idempotente: registrar una URL existente no la duplica."
echo "nginx no se entera de esto: sus upstreams son estaticos."
echo "Ese es el precio de usar configuracion declarativa."
pausa

titulo "12. Inicio de sesión y permisos"
# codigo DESCRIPCION ESPERADO curl... — imprime el status y si es el esperado.
codigo() {
    local texto=$1 esperado=$2; shift 2
    local c; c=$(curl -s -o /dev/null -w "%{http_code}" "$@")
    if [[ "$c" == "$esperado" ]]; then echo -e "  ${VERDE}$c${NC}  $texto"; else echo -e "  ${AMARILLO}$c${NC}  $texto (se esperaba $esperado)"; fi
}
ANA=$(sesion A01234567 alumno2026)
echo "Ana (A01234567) entra con su contraseña; Bruno es A01234568."
echo ""
codigo "contraseña equivocada"                       401 -X POST "$NGINX/sesion" -d '{"usuario":"A01234567","password":"otra"}'
codigo "sin sesion: inscripciones de Ana"           401 "$NGINX/inscripciones?matricula=A01234567"
codigo "Ana ve sus inscripciones"                   200 -H "Authorization: Bearer $ANA" "$NGINX/inscripciones?matricula=A01234567"
codigo "Ana intenta ver las de Bruno"               403 -H "Authorization: Bearer $ANA" "$NGINX/inscripciones?matricula=A01234568"
codigo "Ana intenta inscribir a Bruno"              403 -H "Authorization: Bearer $ANA" -X POST "$NGINX/inscripciones" -d '{"matricula":"A01234568","grupo_id":6}'
codigo "Ana intenta dar de baja a Bruno"            403 -H "Authorization: Bearer $ANA" -X DELETE "$NGINX/inscripciones/A01234568/1"
codigo "Ana intenta ver la lista de alumnos"        403 -H "Authorization: Bearer $ANA" "$NGINX/alumnos"
codigo "Ana intenta apartar un lugar directo"       403 -H "Authorization: Bearer $ANA" -X POST "$NGINX/grupos/6/apartar"
codigo "Ana intenta ver los avisos de coordinacion" 403 -H "Authorization: Bearer $ANA" "$NGINX/notificaciones/coordinacion"
codigo "coordinacion ve la lista de alumnos"        200 -H "$AUTH" "$NGINX/alumnos"
codigo "token con un caracter cambiado"             401 -H "Authorization: Bearer ${ANA}x" "$NGINX/inscripciones?matricula=A01234567"
codigo "el catalogo es publico"                     200 "$NGINX/materias"
echo ""
echo "Cada servicio revisa la firma del token por su cuenta (HMAC con AUTH_SECRET):"
echo "no le pregunta a nadie, asi que no agrega un salto de red por peticion."

echo -e "\n${VERDE}Pruebas terminadas.${NC}"
