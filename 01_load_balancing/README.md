# Fase 1 · Escalado horizontal y load balancing

Tres réplicas de la app detrás de HAProxy, compartiendo el Postgres de la fase 0.
La pregunta de fondo: qué gana el sistema al tener varias copias de la app, y
qué no gana mientras todas dependan de la misma base.

![Arquitectura de la fase 1](diagrams/architecture.svg)

Líneas sólidas: el camino de un request. Punteadas: observabilidad y health
checks. Fuente en [`diagrams/architecture.d2`](diagrams/architecture.d2)
(`make diagrams`).

> Las corridas de E1 a E3 se midieron con Docker. Desde `da2ec21` el lab corre
> en Podman rootless (otra red, otro DNS y un proceso `conmon` por contenedor):
> antes de comparar contra estos números, repetir una corrida base con Podman.

## Cómo correrla

```bash
make up PHASE=01_load_balancing                          # observabilidad + Postgres + 3 réplicas + HAProxy
make load PHASE=01_load_balancing RATE=200 DURATION=5m   # k6 contra HAProxy (script de la fase 0)
make down PHASE=01_load_balancing
```

Perillas sin editar el compose: `APP_REPLICAS` (3), `LB_ALGO`
(`roundrobin` | `leastconn` | `source` | `"hash req.cook(lab_sid)"`: cualquier
algoritmo de `balance`, con argumentos), `STICKY` (`none` | `cookie`: HAProxy
fija cada cliente a una réplica con su propia cookie `SRV`), `SERVER_MAXCONN` (0, sin límite: requests
simultáneos por réplica, el resto espera en la cola de HAProxy), `LB_CPUS` (2),
`READY_CHECK_DB` (`true`: `/readyz` hace ping a Postgres; `false`: no),
`DB_TIMEOUT` (`0s`, sin límite: tope por query, incluida la espera del pool;
al vencer, la app responde 504), `SHUTDOWN_DELAY` (`0s`: tiempo que la réplica
sigue atendiendo con `/readyz` fallando después del `SIGTERM`), las de
fallas del E2, y las de la fase 0 (`PG_CPUS`, `APP_CPUS`, `DB_MAX_CONNS`).

Scripts de carga (`LOAD_SCRIPT`): `constant.js` (default, el de la fase 0) y
`slow.js` (`/slow` bimodal: `SLOW_RATIO=0.1 FAST_MS=10 SLOW_MS=500`) y
`session.js` (`USERS=50` usuarios que vuelven cada ~`THINK_MS=100` ms y suman items a
un carrito guardado en la memoria de una réplica; `sessions_lost` cuenta los
carritos perdidos).
`BASE_URL=http://app:8080` le pega directo a la app sin pasar por HAProxy (con
`APP_REPLICAS=1`, para comparar). Para agregar réplicas con el stack levantado:
`podman compose -f 01_load_balancing/compose.yaml up -d --no-recreate --scale app=4 app`.
Para un deploy gradual, `make rollout PHASE=01_load_balancing` reemplaza las
réplicas de a una: levanta una nueva, espera a que HAProxy la vea UP y recién
ahí frena una vieja (`STOP_GRACE=30` s antes del `SIGKILL`). Las réplicas nuevas
toman el entorno del momento: `make rollout PHASE=01_load_balancing
SHUTDOWN_DELAY=10s` despliega esa configuración.

| Qué | Dónde |
|---|---|
| HAProxy (entrada de la app) | http://localhost:8080 (`X-Instance` dice qué réplica respondió) |
| Dashboard RED | http://localhost:3000/d/lab-overview |
| Prometheus | http://localhost:9090 |

La fase tiene su propio volumen de Postgres: la primera vez arranca con la base
vacía.

## Cómo descubre HAProxy las réplicas

`server-template app 6 app:8080` crea seis slots (`app1`…`app6`) y los llena con
las IPs que devuelve el DNS de la red (aardvark-dns en Podman) para `app`. Los slots sin IP quedan en
MAINT. Dos consecuencias que se vieron al armarla:

- **Los nombres no coinciden.** El slot `app3` de HAProxy puede ser el container
  `app-2`: el orden lo pone la respuesta DNS, no compose.
- **Una réplica parada sale por DNS, no por health check.** Al hacer
  `podman kill` de una réplica, Podman la borra del DNS y HAProxy la pasa a MAINT
  ("No IP for server") sin esperar a que fallen los checks. El health check
  (`inter 2s fall 3`) solo decide cuando el proceso sigue en el DNS pero no
  responde bien, por ejemplo con `podman pause`.

## Cómo medir latencia en esta fase

La referencia de latencia es el resumen de k6. El histograma de la app agrupa
en baldes fijos (el primero va de 0 a 1 ms) y `histogram_quantile` interpola
dentro del balde: con casi todo bajo 1 ms, Grafana muestra un p50 de ~0,5 ms
aunque el real sea 0,2 ms. Los percentiles de Grafana sirven para ver saltos y
tendencias, con un error de hasta el ancho del balde.

## E1a · Latencia contra carga, y cuánto cuesta HAProxy

**Hipótesis.** HAProxy suma entre 50 y 150 µs por request. Cerca del techo el
p50 pasa de µs a decenas de ms, con o sin HAProxy, porque domina la cola.

**Carga.** `APP_REPLICAS=1`, `constant.js` 30 s por corrida. Directo
(`BASE_URL=http://app:8080`) y a través de HAProxy a 200, 4.000 y 7.000 req/s;
solo a través de HAProxy a 12.000, 15.000 y 18.000 (`MAX_VUS=3000`).

**Resultado: el costo de HAProxy.**

| Carga | p50 directo | p50 con HAProxy | p95 directo | p95 con HAProxy |
|---|---|---|---|---|
| 200 | 162 µs | 219 µs | 848 µs | 936 µs |
| 4.000 | 181 µs | 223 µs | 1,00 ms | 980 µs |
| 7.000 | 158 µs | 198 µs | 1,07 ms | 1,04 ms |

HAProxy suma ~40-60 µs al p50; en el p95 la diferencia se pierde en el ruido.
Usó entre 0,6 y 0,8 de sus 2 CPU incluso en el techo: nunca fue el límite.

**Resultado: la curva.**

| Carga | Servido | p50 | p95 | p99 | CPU Postgres | Esperas de pool/s | Descartadas por k6 |
|---|---|---|---|---|---|---|---|
| 200 | 200 | 219 µs | 936 µs | | | | 0 |
| 7.000 | 6.968 | 198 µs | 1,04 ms | | | | 496 |
| 12.000 | 11.950 | 217 µs | 1,53 ms | | 0,82 | 287 | 1.617 |
| 15.000 | 14.300 | **43,9 ms** | 118 ms | 147 ms | **0,99** | 14.076 | 17.759 |
| 18.000 | 14.326 | 187 ms | 229 ms | 259 ms | 1,00 | 14.342 | 106.637 |

Hasta 12.000 los descartes son de k6 creando VUs durante la corrida, no del
sistema. Las celdas vacías son corridas donde no medí ese dato.

```mermaid
xychart-beta
    title "p50 de k6 según la carga (1 réplica, Postgres a 1 CPU)"
    x-axis "Carga ofrecida (req/s, escala no lineal)" ["200", "7k", "12k", "15k", "18k"]
    y-axis "p50 (ms)" 0 --> 200
    line [0.22, 0.20, 0.22, 43.9, 187]
```

```mermaid
xychart-beta
    title "Carga ofrecida (arriba) y servida (abajo)"
    x-axis "Carga ofrecida (req/s, escala no lineal)" ["200", "7k", "12k", "15k", "18k"]
    y-axis "req/s" 0 --> 18000
    line [200, 7000, 12000, 15000, 18000]
    line [200, 6968, 11950, 14300, 14326]
```

Tres zonas:

1. **Hasta ~80 % de uso la latencia es plana.** Los requests casi nunca se
   esperan entre sí: lo que se mide es el tiempo de servicio (~200 µs).
2. **Entre 80 % y 100 % está el codo.** De 12.000 a 15.000 (25 % más de carga)
   el p50 se multiplica por 200. Postgres llega al 99 % de su CPU y casi cada
   request espera una conexión del pool detrás de los demás.
3. **Pasado el techo, lo servido queda plano** en ~14.300 req/s y el excedente
   se descarta. La latencia ya no la decide el servidor sino el cliente: con
   3.000 VUs como tope, la ley de Little da 3.000 ÷ 14.300 ≈ 210 ms; se midieron
   187 ms con 2.892 requests en curso.

**En qué me equivoqué.** Ubiqué el techo en 7.600 req/s y esperaba ver el codo
a 7.000. Ese número era el de Postgres a 0,5 CPU en E4 de la fase 0; a 1 CPU el
techo es ~14.300. A 7.000 el sistema estaba al ~46 % y la latencia ni se movió.

## E1b · Round robin contra least connections

**Hipótesis.**

1. Con `/slow` bimodal y sin límites, el algoritmo no importa: un `sleep` no
   compite por nada, así que las réplicas no se molestan aunque acumulen
   requests.
2. Con `SERVER_MAXCONN=10` aparece la cola de HAProxy; como ningún algoritmo
   elige un servidor lleno, quizás se comporten parecido (pregunta abierta).
3. Con una réplica lenta, round robin le sigue dando un tercio y empeora a
   todos; leastconn ve que acumula sesiones y le manda menos.

**Carga.** 3 réplicas, 40 s por corrida, una con cada `LB_ALGO`.
Escenarios 1 y 2: `slow.js` a 400 req/s (90 % de 10 ms, 10 % de 500 ms; con
`maxconn 10` es ~79 % de la capacidad). Escenario 3: `constant.js` a 3.000 req/s
con una réplica bajada en vivo a 0,05 CPU (`docker update --cpus 0.05`).

**Resultado.**

| Escenario | Algoritmo | p99 rápidos | p99 lentos | Descartadas | Reparto entre réplicas |
|---|---|---|---|---|---|
| 1. sin límites | round robin | 11,2 ms | 501 ms | 0 | 5.330 / 5.277 / 5.277 |
| | leastconn | 11,2 ms | 501 ms | 0 | 5.234 / 5.087 / 5.786 |
| 2. `maxconn 10` | round robin | 71 ms | 554 ms | 0 | cola máxima 20 |
| | leastconn | 124 ms | 620 ms | 0 | cola máxima 10 |

| Escenario 3: una réplica a 0,05 CPU | p50 | p95 | Máx | Servido | Descartadas | Requests a la réplica lenta |
|---|---|---|---|---|---|---|
| round robin | 231 µs | **1,45 s** | 2,07 s | 2.419/s | **21.288** | 33,0k de 100k (33 %), 1.000 en curso |
| leastconn | 225 µs | **1,03 ms** | 288 ms | 2.993/s | **0** | 15,9k de 119k (13 %) |

1. **Sin contención el algoritmo no importa:** p99 idéntico. Confirmado.
2. **Con `maxconn` aparece la cola, y la pagan los requests rápidos:** su p99
   pasa de 11 ms a 71-124 ms porque esperan detrás de los lentos. Es el precio
   de proteger a los servidores con un límite. La diferencia entre algoritmos
   no la tomo como resultado: una corrida de 40 s al 79 % de uso, donde la cola
   varía mucho.
3. **Con una réplica degradada, la diferencia es enorme.** Round robin le siguió
   mandando un tercio; la réplica lenta acumuló los 1.000 VUs de k6 y con eso
   frenó también a las dos sanas: el p95 de todos subió a 1,45 s y k6 descartó
   21.288 iteraciones. Leastconn le bajó la parte al 13 % sin configurar nada,
   y el sistema siguió como si nada.

**Conclusión.** Leastconn no hace más rápido a un sistema sano, pero lo protege
de una réplica que se pone lenta. El mismo mecanismo explica la prueba de
`docker pause`: una réplica congelada es el extremo de una lenta (E2).

## E2 · Una réplica que muere o se congela bajo carga

**Pregunta.** Qué ve el cliente cuando una de las tres réplicas desaparece
(`docker kill`) o se congela (`docker pause`: el proceso sigue en el DNS y
acepta conexiones, pero no responde). Y cuánto mejora cada mecanismo de HAProxy,
de a uno por vez.

**Carga.** 3 réplicas, `constant.js` a 200 req/s durante 45 s. A los 12 s se
mata o se pausa una réplica, y a los 20 s vuelve. Los defaults de la fase son
la línea base; cada corrida suma una perilla:

| Perilla | Default | Qué hace |
|---|---|---|
| `TIMEOUT_SERVER` | `60s` | Cuánto espera HAProxy la respuesta de una réplica |
| `RETRY_ON` | `conn-failure` | Qué fallas reintenta (solo `GET`: los `POST` nunca) |
| `REDISPATCH` | `0` | `1` manda cada reintento a otra réplica |
| `CHECK_INTER` | `2s` | Intervalo del health check (y su timeout); DOWN tras 3 fallas |
| `SERVER_OPTS` | vacío | Parámetros extra del `server-template` |

**Resultado.**

| # | Configuración | Fallas en k6 | Descartadas | p99 | Máx | DOWN tras |
|---|---|---|---|---|---|---|
| 0 | `kill`, línea base | 5 | 7 | 1,6 ms | 8 s | 0,9 s (DNS) |
| 1 | `pause`, línea base | 0 | **2.506** | **19 s** | **20 s** | 10,7 s |
| 2 | + `on-marked-down shutdown-sessions` | 42 | 735 | 33 ms | 10,3 s | 11,2 s |
| 3 | `TIMEOUT_SERVER=1s` | **737** | 18 | 1 s | 1 s | 11,2 s |
| 4a | + `RETRY_ON="conn-failure response-timeout"` | 678 | 197 | 4 s | 4 s | 11,2 s |
| 4b | + `REDISPATCH=1` | 81 | 35 | 1 s | 1 s | 11,1 s |
| 5 | + `CHECK_INTER=500ms` | 20 | 24 | 1 s | 1 s | **3,0 s** |
| 6 | + `observe layer7 error-limit 5 on-error mark-down` | 11 | 14 | 31 ms | 1 s | **1,1 s** |
| 7 | solo `LB_ALGO=leastconn` | **0** | **0** | 1,8 ms | 20 s | 11,2 s |
| 8 | todo junto (7 + 6) | **1** | 0 | 2,5 ms | 1 s | 3,0 s |

De la corrida 4b en adelante, todas las fallas son `POST`.

1. **Un proceso muerto es fácil; uno congelado, no.** El `kill` sale del DNS
   en menos de un segundo. Los 5 errores son requests que ya estaban en vuelo:
   HAProxy los reintentó 3 veces contra la IP muerta (4 × `timeout connect 2s`
   = 8 s) y devolvió 503. El `pause` tarda 10,7 s en detectarse (3 checks × 2 s
   de timeout más los intervalos). Mientras tanto, la réplica congelada retiene
   cada request que le toca, y con eso se lleva los VUs de k6: los sanos quedan
   sin tráfico y se descartan 2.506 iteraciones.
2. **Un timeout no saca el problema: lo cambia por errores rápidos.** Con 1 s,
   las esperas de 20 s pasan a ser 737 errores 504.
3. **Reintentar solo sirve si el reintento va a otra réplica.** Sin redispatch,
   los 3 reintentos van a la misma réplica congelada: el error tarda 4 s en vez
   de 1, y contra un endpoint lento serían 4 veces la carga. Con redispatch
   quedan 81 fallas, todas `POST`.
4. **Los `POST` son el piso de errores.** No se reintentan para no duplicar
   ítems. Bajar ese piso pide claves de idempotencia (fase 4).
5. **Detectar más rápido achica la ventana de daño.** De 10,7 s a 3 s con checks
   cada 500 ms, y a 1,1 s con el chequeo pasivo (`observe layer7`: 5 errores
   seguidos en tráfico real marcan la réplica DOWN sin esperar al check).
6. **Leastconn solo casi borra el impacto**, sin tocar ningún timeout: la
   réplica congelada acumula sesiones y deja de recibir. Pero el máximo sigue en
   20 s: los pocos requests que entraron antes esperan toda la pausa. Sin
   timeout, esa cola no se arregla.
7. **Todo junto: 1 falla en 9.101 requests, p99 de 2,5 ms.** Esta vez el DOWN
   lo marcó el check rápido y no el pasivo: leastconn le mandó tan poco tráfico
   a la réplica congelada que no juntó los 5 errores.
8. **`shutdown-sessions` libera a los clientes al marcar DOWN, pero es tarde y
   brusco.** Corta 492 sesiones de golpe a los 11 s; sirve más como complemento
   de una detección rápida que solo.

**La combinación recomendada** queda documentada y no como default, para que la
fase siga midiendo contra la misma línea base:

```bash
make up PHASE=01_load_balancing LB_ALGO=leastconn TIMEOUT_SERVER=1s \
  RETRY_ON="conn-failure response-timeout" REDISPATCH=1 CHECK_INTER=500ms \
  SERVER_OPTS="observe layer7 error-limit 5 on-error mark-down"
```

`TIMEOUT_SERVER=1s` vale para estos endpoints, que responden en
microsegundos. En otro servicio el timeout sale de su latencia real (por
ejemplo, unas veces su p99.9), o corta requests sanos.

### Escrituras fantasma

En las corridas 5 y 6 la base terminó con un ítem más que las respuestas 201
que recibió k6: el cliente vio un error, pero la fila existe. El mecanismo
probable, que no probé: el `INSERT` llegó a Postgres y se confirmó, la réplica
quedó pausada antes de responder, y HAProxy cortó por timeout. **Un timeout no
dice que la operación no ocurrió**, solo que no llegó la respuesta. Es otra
razón para las claves de idempotencia.

### Una capa de reintentos escondida en el cliente

En el `kill`, HAProxy contó 55 respuestas 5xx y k6 solo 5 fallas, casi todas
`POST`, aunque la mayoría del tráfico son `GET`. La sospecha: el cliente HTTP
de Go (el de k6) reintenta solo, sin avisar, un request idempotente cuando la
conexión reusada se cierra sin respuesta (está documentado en
`net/http.Transport`).

Para comprobarlo repetí el `kill` con y sin reuso de conexiones en k6
(`--no-connection-reuse`: cada request abre una conexión, y Go no tiene qué
reintentar):

| | Requests según k6 | Requests según HAProxy | 5xx en HAProxy | Fallas en k6 |
|---|---|---|---|---|
| con reuso (default) | 9.095 | 9.143 | 55 (48 `GET`, 7 `POST`) | 7 (6 `POST` con `EOF`, 1 `GET`) |
| sin reuso | 9.101 | 9.101 | 29 | 29 (respuestas 503) |

Con reuso, HAProxy recibió 48 requests más de los que k6 cuenta: exactamente
los 48 `GET` que fallaron y Go reenvió sin decirle a k6. Sin reuso, los números
cierran y cada 503 llega a k6 como 503. Lo que no sé explicar todavía es por qué
HAProxy, con la conexión reusada, la cierra en vez de mandar el 503: el log
registra un 503 en los dos casos.

Esto tiene dos consecuencias:

- **Los reintentos se multiplican entre capas.** En la línea base, un `GET`
  puede ser 4 intentos en HAProxy (1 + `retries 3`), y si Go lo reenvía, 4 más.
  Con tres capas que reintentan 3 veces cada una son 4 × 4 × 4 = 64 intentos
  abajo por request del usuario, justo cuando el servicio está peor. Lo usual
  es reintentar en una sola capa y limitar los reintentos con un presupuesto
  (fase 5).
- **Cada extremo cuenta distinto.** Mirando solo k6, el `kill` costó 7 errores;
  el sistema tuvo 55. Hay que medir en los dos lados.

### Otros detalles

- Al despertar de un `pause`, la réplica procesa los health checks que quedaron
  encolados con el contexto ya cancelado, y la app registra 503 falsos en
  `/readyz`. HAProxy ya cerró esas conexiones, así que no afectan su estado.

## E3 · `/readyz` con y sin la base

**Pregunta.** ¿`/readyz` debería hacer ping a Postgres? Si lo hace y la base
cae, todas las réplicas salen del balanceador y se cae todo, incluso lo que no
usa la base. Si no lo hace, las réplicas siguen en rotación y solo fallan los
requests que usan la base. Pero ¿fallan rápido?

**Carga.** 3 réplicas, 120 s por corrida, con dos k6 en paralelo:
`constant.js` a 200 req/s contra `/items` (usa la base) y `slow.js` a 50 req/s
contra `/slow` de 10 ms (no la usa). Van en k6 separados para que, si los
requests a la base se cuelgan, no le roben los VUs a `/slow`. A los 30 s
Postgres cae (`docker kill` o `docker pause`) y a los 70 s vuelve: 40 s sin base.

**Resultado.**

| | Falla | `READY_CHECK_DB` | `DB_TIMEOUT` | Fallas `/slow` | Fallas `/items` | Descartadas `/items` | Máx `/items` | Réplicas |
|---|---|---|---|---|---|---|---|---|
| A | `kill` | `true` | 0 | **1.570** (503) | 5.888 | 2.391 | 60 s | DOWN a los 11 s, UP 3–4 s después de la base |
| B | `kill` | `false` | 0 | 0 | 172 | **8.138** | 60 s | siempre UP |
| C | `pause` | `true` | 0 | **1.534** (503) | 461 | 7.504 | 40 s | DOWN a los 10–12 s, UP 2–4 s después |
| D | `pause` | `false` | 0 | 0 | 0 | 7.504 | 40 s | siempre UP |
| E | `kill` | `false` | `1s` | **0** | 7.820 (504) | **151** | **1 s** | siempre UP |
| F | `pause` | `false` | `1s` | **0** | 7.673 (504) | **151** | **1 s** | siempre UP |

1. **Con el check, la caída de la base tira también lo que no la usa.** Unos
   11 s después del `kill` o el `pause` (3 checks fallidos), HAProxy marca DOWN
   las tres réplicas y responde 503 a todo: `/slow` perdió un 26 % de sus
   requests sin necesitar la base. Al volver Postgres, las réplicas tardan
   3–4 s más en volver (`rise 2` × `inter 2s`).
2. **Sin el check ni timeout, matar la base no hace fallar rápido: cuelga.** La
   hipótesis era que en B `/items` daría 500 todo el tiempo. Hubo solo 170: la
   mayoría de los requests esperaron hasta que Postgres volvió, y dos llegaron
   al `timeout server` de 60 s de HAProxy. La explicación que no probé:
   `docker kill` destruye el container sin avisarles a las conexiones abiertas
   del pool, las queries en curso esperan una respuesta que no llega, y con las
   10 conexiones colgadas los requests nuevos esperan un lugar en el pool, sin
   límite. Por eso B y D se parecen tanto: muerta o congelada, para la app la
   base es igual de lenta.
3. **El check funcionaba como un timeout disfrazado.** En A, una vez DOWN las
   réplicas, cada request a `/items` recibe un 503 inmediato de HAProxy, y k6
   descarta menos que en B. El check convierte esperas en errores rápidos, pero
   al costo de tirar todo lo demás.
4. **Con `DB_TIMEOUT=1s` se consigue lo mismo sin ese costo.** Cada request a
   `/items` durante la caída falla con 504 en a lo sumo 1 s (unos 8.000: 40 s ×
   200 req/s), `/slow` no pierde ninguno, las réplicas nunca salen de rotación y
   k6 casi no descarta: las 151 descartadas aparecen iguales en las dos corridas,
   así que parecen del arranque de k6. `kill` y `pause` quedan iguales.
5. **La recuperación es inmediata.** El último error aparece 0,7 s después del
   `docker start` (lo que tarda Postgres en arrancar) y 0,1 s después del
   `unpause`, sin el `rise` de los health checks.

**Conclusión.**

| | Con check | Sin check, sin timeout | Sin check + `DB_TIMEOUT` |
|---|---|---|---|
| Lo que no usa la base | cae (503) | anda | **anda** |
| Lo que usa la base | 503 rápido | se cuelga | **504 en ≤ 1 s** |
| Recuperación | +3–4 s | lenta (colgados) | **inmediata** |

Para un sistema que depende de la base, lo mejor es que `/readyz` **no** la
chequee, siempre que haya un timeout de queries. Lo que el check hacía bien
(fallar rápido) lo hace el timeout, y sin sacar de rotación réplicas que
pueden seguir atendiendo otras rutas. Lo que ninguna opción resuelve es que
`/items` falle sin base: eso pide otra fuente de datos, como réplicas de
lectura (fase 2) o caché (fase 3).

La combinación recomendada queda documentada y no como default, para no mover
la línea base:

```bash
make up PHASE=01_load_balancing READY_CHECK_DB=false DB_TIMEOUT=1s
```

**Cómo elegir el timeout.** Mayor que la query legítima más lenta, con margen
(unas veces su p99.9), y menor que el timeout de quien llama, para que la app
responda con su propio error antes de que HAProxy corte con uno genérico. Acá
una query tarda ~0,2 ms y el peor p99 medido, con Postgres saturado en E1a, fue
259 ms: 1 s sobra. Con la combinación del E2 (`TIMEOUT_SERVER=1s`) habría que
bajarlo, por ejemplo a 500 ms. Y cuanto más largo, más se acumula durante una
falla: a 200 req/s, 1 s son ~200 requests esperando; 2 s serían ~400, cerca
del tope de VUs.

**504 o 503.** La app responde 504 Gateway Timeout cuando vence `DB_TIMEOUT`:
"esperé a algo de lo que dependo y no respondió a tiempo". El 503 Service
Unavailable es para rechazar rápido sin intentar (un circuit breaker abierto,
una dependencia que se sabe caída), normalmente con `Retry-After`. Un `GET` con
504 se puede reintentar; un `POST` no sin claves de idempotencia, porque el
`INSERT` pudo haberse hecho igual (ver escrituras fantasma en E2).

Mejora pendiente: cuando la app no puede ni conectarse a la base (el DNS no
encuentra `postgres`), hoy responde 500; lo correcto sería 503.

## E4 · Estado en memoria y sticky sessions

**Pregunta.** La app guarda un carrito en la memoria de la réplica que creó la
sesión (`POST /session`, `POST /session/cart`). ¿Qué pasa cuando el balanceador
manda al usuario a otra réplica? ¿Las sticky sessions lo resuelven, y a qué
costo?

**Hipótesis.** Sin persistencia, roundrobin manda ~2/3 de los requests a una
réplica que no tiene la sesión. Las sticky sessions lo arreglan mientras nada
cambie, pero no salvan el estado cuando una réplica muere, y atan la carga a
las réplicas que ya estaban.

**Carga.** 3 réplicas, `session.js` a 200 req/s durante 60 s, 50 usuarios que
vuelven cada ~100 ms y suman un item por vez. Si el carrito que devuelve la app
no es el esperado (404 o cuenta distinta), el usuario lo perdió y crea otro.
Cada corrida arranca con réplicas nuevas.

```bash
make up PHASE=01_load_balancing STICKY=cookie   # o LB_ALGO=source, LB_ALGO="hash req.cook(lab_sid)"
make load PHASE=01_load_balancing LOAD_SCRIPT=session.js RATE=200 DURATION=60s
```

**Resultado.**

| | Persistencia | Carritos OK | Perdidos | Sesiones creadas | Sesiones en memoria al final | Requests por réplica |
|---|---|---|---|---|---|---|
| 1 | ninguna (roundrobin) | **33,3 %** | 7.973 | 8.023 | **7.893** (2.743 / 2.651 / 2.499) | parejo, 332 req/s en total |
| 2 | `STICKY=cookie` | **100 %** | 0 | 50 | 17 / 17 / 16 | 4.135 / 4.109 / 3.931 |
| 3 | `LB_ALGO=source` | 100 % | 0 | 50 | **50 / 0 / 0** | **12.052** / 52 / 51 |
| 4 | `hash req.cook(lab_sid)` | 99,15 % | 101 | 151 | 47 / 53 / 51 | parejo |
| 5 | cookie + `podman kill` de una réplica a los 20 s | 99,86 % | **16** | 66 | 25 / 25 (la muerta tenía 16) | — |
| 6 | cookie + scale a 4 réplicas a los 20 s | 100 % | 0 | 50 | 17 / 16 / 17 / **0** | la nueva: **29** (solo health checks) |

1. **Sin persistencia se pierde el carrito en 2 de cada 3 requests**, justo lo
   que da roundrobin con 3 réplicas. Y cuesta más de lo que parece: cada pérdida
   obliga a crear otra sesión, así que 200 req/s de usuarios se vuelven 332, y
   cada sesión abandonada queda **huérfana** en la memoria de su réplica hasta el
   TTL de 10 minutos: 7.893 sesiones vivas para 50 usuarios. En una app real que
   crea un carrito vacío en silencio en vez de responder 404, el usuario solo
   vería que su carrito se vacía.
2. **La cookie de HAProxy lo resuelve por completo** mientras las réplicas no
   cambien: 0 pérdidas, 50 sesiones, ~17 usuarios por réplica. HAProxy agrega
   su propia cookie `SRV` (derivada de la IP:puerto de la réplica, `dynamic`) y
   la app no se entera.
3. **Por IP de origen, todo va a una réplica.** Los 50 usuarios salen de la IP
   de k6, como pasa con usuarios detrás de un NAT, un proxy corporativo u otro
   balanceador: la persistencia es perfecta y el balanceo, nulo.
4. **El hash de la cookie de la app llega tarde.** El `POST /session` no trae
   cookie (o trae la de la sesión vieja), así que la sesión se crea en una
   réplica que no es la que después elige el hash con el id nuevo. Acierta 1
   de cada 3 veces: ~2 intentos fallidos por usuario, 50 × 2 ≈ 101 pérdidas,
   y otras tantas huérfanas. Para que el hash sirva, la clave tiene que
   existir antes que el estado (un id de usuario, no uno que genera la réplica).
5. **Sticky no salva el estado.** Al matar una réplica se perdieron sus 16
   carritos de golpe: 14 como 404 en la réplica a la que HAProxy los movió, y 2
   que estaban en vuelo y fallaron después de 8 s (los reintentos contra la IP
   muerta del E2). Los usuarios se repartieron en las dos que quedaron, 25 y 25.
6. **Escalar no ayuda a los usuarios que ya están.** La cuarta réplica terminó
   sin una sola sesión y con 29 requests, todos health checks: cada usuario
   sigue pegado a su réplica. Agregar capacidad solo sirve para usuarios nuevos,
   así que una réplica saturada lo sigue estando hasta que sus sesiones expiran.

**En qué me equivoqué: el generador también puede ser sticky.** La primera
versión de `session.js` no tenía tiempo de espera entre acciones, y sin
persistencia se perdía solo el 2 % de los carritos. k6 despachaba los 50 VUs
siempre en el mismo orden, y un usuario que perdía su carrito hacía dos
requests en la misma iteración (el `add` fallido y el `create` nuevo): cada
vuelta sumaba 51 requests, múltiplo de 3, y roundrobin pegaba a los otros 49
usuarios a su réplica por casualidad. El único que perdía quedaba atrapado para
siempre: 4 pérdidas por segundo exactas. Con `THINK_MS` aleatorio el orden se
desarma y aparece el 67 % real. Un cliente demasiado regular puede esconder
justo lo que se quiere medir.

**Conclusión.**

| | Sin persistencia | Cookie del balanceador | IP de origen | Hash de la sesión |
|---|---|---|---|---|
| Carritos perdidos | 2 de cada 3 | 0 | 0 | uno o dos por usuario al crear la sesión |
| Reparto de carga | parejo | parejo al arrancar | todo a una réplica | parejo |
| Réplica que muere | — | pierde sus sesiones | pierde sus sesiones | pierde sus sesiones |
| Réplica nueva | recibe carga | solo usuarios nuevos | remapea casi todo* | remapea casi todo* (y se pierden) |

\* No medido: con el `hash-type map-based` por defecto, la documentación de
HAProxy dice que cambiar la cantidad de servidores redistribuye la mayoría de
las claves; `consistent` movería solo una parte.

Las sticky sessions esconden el problema, no lo resuelven: el estado sigue
viviendo en un solo proceso. Lo que lo resuelve es sacar el estado de la réplica
(a Postgres, o a un Redis compartido en la fase de caché) para que cualquier
réplica pueda atender a cualquier usuario. Ahí la persistencia queda como
optimización (aprovechar una caché local), no como requisito.

## E5 · Deploy gradual

**Pregunta.** ¿Se pueden reemplazar todas las réplicas sin que ningún usuario
vea un error? ¿Qué tiene que hacer la app al apagarse, y qué puede tapar el
balanceador?

**Hipótesis.** Sin drenaje, al frenar cada réplica vieja falla lo que HAProxy le
mande entre que la réplica cierra y que él se entera. Con `SHUTDOWN_DELAY` mayor
que lo que tarda HAProxy en sacarla (3 checks fallidos con `inter 2s`), no falla
nada. Ningún deploy salva el estado en memoria del E4.

**Carga.** 3 réplicas, 200 req/s durante 90 s y, a los 20 s, `make rollout`:
reemplaza las réplicas de a una (levanta una nueva, espera a que HAProxy la
chequee bien, frena una vieja). Los errores se cuentan en el log de HAProxy,
no en k6 (ver abajo).

```bash
make up PHASE=01_load_balancing SHUTDOWN_DELAY=10s
make load PHASE=01_load_balancing RATE=200 DURATION=90s &
sleep 20; make rollout PHASE=01_load_balancing SHUTDOWN_DELAY=10s
```

**Resultado.**

| | Configuración | Errores en HAProxy | Fallas que vio k6 | Máx k6 | Duración del rollout |
|---|---|---|---|---|---|
| A | `SHUTDOWN_DELAY=0s` | **63** (503 tras 7–8 s) | 10 (+16 descartadas) | 8 s | 8 s |
| B | `SHUTDOWN_DELAY=10s` | **0** | 0 | 162 ms | **40 s** |
| C | `SHUTDOWN_DELAY=0s` + `REDISPATCH=1` | 0, pero **78 requests de ~2 s** | 0 | 2,08 s | 10 s |
| D | B con `session.js` y `STICKY=cookie` | 0 | 0 | 1,9 ms | 38 s, **68 carritos perdidos** de 50 usuarios |

1. **Sin drenaje, cada réplica frenada deja una ráfaga de 503 lentos.** En A los
   63 errores caen en tres ventanas de ~0,5 s, justo al frenar cada vieja. La
   app cierra enseguida y el contenedor desaparece, pero HAProxy le sigue
   mandando requests hasta que el DNS deja de devolver su IP. Uno por réplica
   recibe conexión rechazada (`SC`); el resto va a una IP que ya no existe, nadie
   contesta, y espera `timeout connect` 2 s × 4 intentos (`sC`): 8 s para un 503.
2. **Con 10 s de drenaje no falla nada.** Al recibir `SIGTERM` la réplica sigue
   atendiendo con `/readyz` fallando; HAProxy la marca DOWN después de 3 checks
   (unos 4–6 s, no lo medí exacto) y cuando la réplica cierra ya no le llega
   tráfico. El precio es el tiempo: el rollout pasa de 8 a 40 s, 10 s por réplica.
3. **El balanceador puede tapar el apagado brusco, a medias.** Con `REDISPATCH=1`
   el reintento por fallo de conexión va a otra réplica: 0 fallas, pero 78
   requests esperaron los 2 s del primer intento. Incluye POST (201): reintentar
   es seguro porque la conexión nunca se abrió y el request no llegó a salir.
   Sirve de red de seguridad, no reemplaza al drenaje.
4. **El deploy borra todos los carritos, y algunos más de una vez.** En D no hubo
   un solo error HTTP, pero se perdieron 68 carritos de 50 usuarios: al drenar una
   réplica vieja, sus usuarios pasaron a las demás, entre ellas otras viejas que
   después también se reemplazaron (una cuenta estimada, no medida por paso:
   ~17, ~23 y ~28 usuarios por reemplazo suman 68). Es el E4
   visto desde otro lado: con estado en memoria, cada deploy es una caída para el
   usuario aunque las métricas HTTP digan 100 %.

**k6 subestima los errores.** En A, HAProxy registró 63 respuestas 503 y k6
solo 10 fallas. Es la capa de reintentos del E2: HAProxy cierra la conexión del
cliente sin mandar el 503, el cliente HTTP de Go reenvía en silencio los `GET`
por otra conexión, y solo los `POST` llegan a k6 como error. Lo que sí delata
el problema en k6 es la latencia máxima de 8 s y las iteraciones descartadas.

**En qué me equivoqué: una réplica nueva entra antes del primer check.** La
primera versión de `rollout.sh` esperaba a que HAProxy contara N+1 servidores
UP, y se cumplía en medio segundo. En las stats, un slot que el DNS acaba de
llenar aparece `UP 1/3 INI`: HAProxy lo pone en servicio en cuanto tiene IP
("UP/READY (resolves again)"), y el primer check bien llega ~3 s después. Con
esta app no rompe nada porque arranca en milisegundos, pero una que tarde en
calentar recibiría tráfico antes de estar lista. Se corrige con
`init-state fully-down` en el `server-template` (entra recién con `rise` checks
bien); no lo apliqué para no cambiar la línea base. El script ahora espera a
que la réplica nueva, por su IP, pase un check `L7OK`.

**Conclusión.**

| | Sin drenaje | Drenaje en la app | Reintento en el balanceador |
|---|---|---|---|
| Errores | ráfaga de 503 por réplica | ninguno | ninguno |
| Latencia | requests de 8 s | normal | requests de 2 s |
| Duración del deploy | segundos | `SHUTDOWN_DELAY` por réplica | segundos |
| Depende de | — | que la app maneje `SIGTERM` | que el fallo sea de conexión |

Para no cortar tráfico, la réplica tiene que avisar que se va (`/readyz` en
falso) y seguir atendiendo hasta que el balanceador deje de mandarle; el
`stop_grace_period` tiene que cubrir ese tiempo más el cierre. Elegir
`SHUTDOWN_DELAY`: mayor que `fall × inter` más el timeout del check (acá
3 × 2 s más margen: 10 s). Y nada de eso protege el estado en memoria.

## E6 · ¿Escalar la app sube el techo?

**Pregunta (abierta desde la fase 0).** Si el cuello de botella es Postgres,
¿tres réplicas sirven más que una?

**Hipótesis.** No: el techo queda en ~14.500 req/s porque Postgres a 1 CPU no
da más. Con `PG_CPUS=2` el techo sube y el límite se mueve a otro lado.

**Carga.** `constant.js` 30 s por corrida (`MAX_VUS=3000`), stack nuevo por
configuración.

**Resultado.**

| Configuración | Carga | Servido | p50 | p95 | p99 | CPU Postgres | CPU app (total) | Esperas de pool/s | Descartadas |
|---|---|---|---|---|---|---|---|---|---|
| 1 réplica | 15.000 | 14.290 | 63 ms | 130 ms | 165 ms | 1,00 | 0,86 | 14.264 | 18.197 |
| 1 réplica | 18.000 | 14.383 | 187 ms | 232 ms | 265 ms | 0,99 | 0,95 | 14.494 | 104.639 |
| 3 réplicas | 15.000 | 14.454 | 41 ms | 91 ms | 116 ms | 1,00 | 1,21 | 14.367 | 14.353 |
| 3 réplicas | 18.000 | 14.443 | 155 ms | 311 ms | 379 ms | 1,00 | 1,25 | 14.588 | 101.956 |
| 3 réplicas, `PG_CPUS=2` | 18.000 | **17.805** | 0,3 ms | 5 ms | 18 ms | 1,30 | 1,80 | 1.651 | 3.997 |
| 3 réplicas, `PG_CPUS=2` | 24.000 | **22.491** | 21 ms | 115 ms | 173 ms | 1,61 | 1,79 | 19.248 | 41.444 |
| 3 réplicas, `PG_CPUS=2` | 30.000 | 24.102 | 105 ms | 225 ms | 283 ms | 1,71 | 1,89 | 24.623 | 172.589 |

1. **Tres réplicas no suben el techo.** Con una o con tres, lo servido queda en
   ~14.300–14.450 req/s con Postgres al 100 % de su CPU. Una sola réplica usaba
   menos de la mitad de sus 2 CPU: la app nunca fue el límite.
2. **Más réplicas, más conexiones peleando por la misma CPU.** A 18.000, tres
   réplicas (30 conexiones) tienen peor cola que una (10): p99 379 ms contra
   265 ms. Mismo trabajo, más contención.
3. **Duplicar la CPU de Postgres sube el techo ~68 %,** a unos 24.000 req/s. A
   18.000 ya no hay cola (p50 0,3 ms). Arriba de 24.000 Postgres usa 1,6–1,7 de
   sus 2 CPU con los pools llenos (30 conexiones en uso, 24 mil esperas por
   segundo): no separé si el nuevo límite es el pool o Postgres. HAProxy (1,3
   de 2 CPU) y k6 (3,7 CPU) empiezan a pesar.

**Trampa de medición: `rate()` de cAdvisor con ventanas cortas.** cAdvisor
publica cada muestra con el timestamp de su lectura, y las muestras guardadas
quedan separadas 6,5–12 s aunque el scrape sea cada 5 s. Un `rate(...[10s])` a
menudo tiene una sola muestra y no devuelve nada: la primera tanda de estas
corridas dio la CPU de Postgres en 0 y 0,4 estando al tope. Con ventanas de
20 s o más (Grafana usa `$__rate_interval`) no pasa.

## E7 · ¿Cuántas réplicas entran antes de quedarse sin conexiones?

**Pregunta (abierta desde la fase 0).** Cada réplica abre hasta 10 conexiones y
Postgres acepta 50 (`max_connections`, con 3 reservadas para superusuarios).
¿Cuántas réplicas entran?

**Hipótesis.** 4 entran (40). Con 5 (50) alguna réplica no consigue su última
conexión. Como `lab` es superusuario (lo crea así la imagen oficial con
`POSTGRES_USER`), la app puede ocupar también las 3 reservadas y el exporter,
que no lo es, quedaría afuera primero.

**Carga.** `constant.js` a 18.000 req/s durante 30 s para llenar todos los
pools, stack nuevo por corrida. Mientras corre, un `psql` como `lab` intenta
contar conexiones cada 2 s.

**Resultado.**

| Réplicas | Conexiones de la app | Servido | 5xx | Rechazos en Postgres | Réplicas con errores | `psql` de diagnóstico |
|---|---|---|---|---|---|---|
| 4 | 40 | 13.888 req/s | 0 | 0 | ninguna | entra |
| 5 | 50 | **10.660 req/s** | 1.203 | 1.239 | 1 de 5 | **no entra** (19 de 20 intentos) |
| 6 | 60 | **6.016 req/s** | 3.360 | 3.393 | las 6 | **no entra** (19 de 20) |

1. **Entran 4.** Con 5, la app más el exporter suman 51 contra un tope de 50, y
   una réplica falla cada vez que intenta abrir su décima conexión: todos los
   errores fueron suyos (500 en la app, `FATAL: sorry, too many clients already`
   en Postgres). Con 6 fallan todas.
2. **Quedarse sin conexiones tira el throughput, no solo da errores.** Con 5
   réplicas se sirvió un 23 % menos que con 4, aunque solo fallaba una; con 6, un
   57 % menos. Mi explicación, sin medir: cada intento rechazado no es gratis
   (Postgres arranca un proceso, autentica y lo rechaza) y los requests de las
   réplicas afectadas esperan esos intentos.
3. **Con la app como superusuario, el administrador queda afuera.** Las 3
   conexiones reservadas son para entrar a diagnosticar cuando todo está lleno,
   pero la app también es superusuario y se las come: el `psql` no pudo entrar
   en ningún momento con 5 o 6 réplicas, justo cuando hacía falta mirar.
4. **El exporter no se apagó, pero eso no prueba que siguiera midiendo.**
   `pg_up` estuvo siempre en 1, y lo leí como que conservaba su conexión. En la
   fase 2 (E1, trampas de medición) la misma saturación mostró que `pg_up` y
   `up` siguen en 1 mientras las métricas de conexiones dejan de tener muestras.
   Acá no revisé esas series, así que no sé si el exporter midió durante la
   saturación.

**Conclusión.** La cuenta a respetar es `réplicas × pool + exporter + margen
para administración < max_connections - reservadas`, y la app tiene que usar un
rol sin superusuario para que las reservadas sigan siendo del administrador.
Con esta configuración el tope es 4 réplicas; para pasar de ahí hace falta un
pooler delante de Postgres (PgBouncer, fase 2) que reparta muchas conexiones
de clientes en pocas del servidor.

## Conclusiones de la fase

1. **HAProxy cuesta poco:** ~50 µs por request y menos de 1 CPU en el techo
   (E1a). El balanceador nunca fue el límite.
2. **El algoritmo importa cuando una réplica anda mal.** Con réplicas iguales,
   roundrobin y leastconn empatan; con una lenta o congelada, leastconn deja de
   alimentarla y es la mejora más grande de todas (E1b, E2).
3. **Alguien tiene que cortar las esperas.** Un proceso congelado no puede
   aplicar su propio timeout: lo hace el que llama (`timeout server`, checks
   rápidos, `observe`). Y `/readyz` no debería depender de la base si hay
   timeout de queries (E2, E3).
4. **El estado en memoria no escala.** Las sticky sessions lo esconden mientras
   nada cambie; una réplica que muere, un scale-up o un deploy lo rompen (E4, E5).
5. **Un deploy sin cortes necesita drenaje:** avisar por `/readyz` y seguir
   atendiendo hasta que el balanceador deje de mandar tráfico (E5).
6. **Escalar la app no escala la base.** Ni el techo de requests ni las
   conexiones crecen con las réplicas: lo marca Postgres (E6, E7).

## Equivalentes en AWS

| Lab | AWS |
|---|---|
| HAProxy | Application Load Balancer (HTTP) / Network Load Balancer (TCP) |
| `server-template` + DNS de la red | Target groups con registro automático desde ECS o un Auto Scaling group |
| Health checks a `/readyz` (`inter`, `fall`, `rise`) | Health checks del target group (intervalo, umbral de healthy/unhealthy) |
| `SHUTDOWN_DELAY` + drenaje | Deregistration delay del target group (300 s por defecto) |
| `STICKY=cookie` | Stickiness del ALB (cookie `AWSALB` por duración, o basada en una cookie de la app) |
| `make rollout` | Rolling update de ECS (`minimumHealthyPercent` / `maximumPercent`) |
| `max_connections` y el pool por réplica | Límite de conexiones de RDS según el tamaño de instancia; RDS Proxy como pooler |

## Qué sigue

**Fase 2: base de datos.** Postgres solo, después con PgBouncer, después con
réplicas. Preguntas que deja esta fase:

- ¿PgBouncer deja correr 6 o más réplicas sobre unas 20 conexiones reales, sin
  el colapso del E7? ¿Cuánto cuesta en latencia?
- Con un 90 % de lecturas, ¿réplicas de lectura suben el techo del E6 sin
  agrandar el Postgres principal?
- ¿Qué pasa con la consistencia cuando una escritura va al principal y la
  lectura siguiente a una réplica atrasada?
