# Fase 2 · Base de datos

El stack de la fase 1 (HAProxy y réplicas de la app) con la base como
protagonista: primero un pooler de conexiones (PgBouncer) entre la app y
Postgres, después réplicas de lectura y por último failover automático. La
pregunta de fondo: qué se puede escalar de una base relacional y qué cuesta
cada pieza que se agrega.

![Arquitectura de la fase 2](diagrams/architecture.svg)

Líneas sólidas: el camino de una query. Punteadas: observabilidad. Fuente en
[`diagrams/architecture.d2`](diagrams/architecture.d2) (`make diagrams`).

## Cómo correrla

```bash
make up PHASE=02_database                                # directo a Postgres (línea de base)
make up PHASE=02_database DB_VIA=pgbouncer               # la app pasa por PgBouncer
make up PHASE=02_database DB_VIA=pgbouncer DB_READ_VIA=pgbouncer/lab_ro  # lecturas a las réplicas
make load PHASE=02_database RATE=18000 DURATION=2m
make down PHASE=02_database
```

Perillas propias:

- `DB_VIA` (`postgres` | `pgbouncer`): el host al que apunta `DATABASE_URL`
  (escrituras, y lecturas si no hay `DB_READ_VIA`).
- `DB_READ_VIA` (`host/db`: `replica1/lab`, `pgbouncer/lab_ro`; vacío = todo
  al primario) y `DB_READ_MAX_CONNS` (default `DB_MAX_CONNS`): el pool de
  lectura de la app.
- `PGB_POOL_SIZE` (10): conexiones reales de PgBouncer **por base** (`lab` y
  `lab_ro` tienen una cada una).
- `PGB_ROUND_ROBIN` (0): `server_round_robin` de PgBouncer.
- `PGB_LOGIN_RETRY` (15): `server_login_retry` de PgBouncer, en segundos (E4d).
- `REPLICA_CPUS` (1): CPU de cada réplica.
- `WRITE_RATIO` (0.1, en `make load`): proporción de escrituras de k6.
- `READ_YOUR_WRITES` (`off` | `lsn`): token LSN para leer lo propio (E3).
- `PG_SYNC_STANDBYS` (vacío = asíncrono; p. ej. `ANY 1 (replica1, replica2)`) y
  `PG_SYNC_COMMIT` (`on`): replicación sincrónica en el primario.
- `LOAD_SCRIPT=ryw.js` con `READ_DELAY_MS` (0): escribir y leer lo escrito.
- `LOAD_SCRIPT=failover.js` con `RUN_ID` (`manual`): mitad lecturas, mitad
  escrituras, cada escritura confirmada queda en la salida de k6 (E4).
- `LOAD_SCRIPT=indexes.js`: `GET /items?name=` (los últimos 20 de un nombre) y
  escrituras con los mismos nombres, en la proporción de `WRITE_RATIO` (E5).

Hereda todas las de la fase 1 (`APP_REPLICAS`, `LB_ALGO`,
`DB_TIMEOUT`, `READY_CHECK_DB`, las de fallas de HAProxy...) y las de la fase 0
(`PG_CPUS`, `APP_CPUS`, `DB_MAX_CONNS`).

PgBouncer (`edoburu/pgbouncer`, 1.26.1) corre en modo `transaction` con la
configuración de [`pgbouncer/pgbouncer.ini`](pgbouncer/pgbouncer.ini):
`max_client_conn` 1000, `max_prepared_statements` 200 (pgx prepara cada query)
y `cpus: 1`, porque es de un solo hilo y así su saturación se lee directo como
CPU en 1,0.

| Qué | Dónde |
|---|---|
| HAProxy (entrada de la app) | http://localhost:8080 |
| Dashboard RED (fila PgBouncer) | http://localhost:3000/d/lab-overview |
| Prometheus | http://localhost:9090 |

La fase tiene sus propios volúmenes: la primera vez el primario arranca con la
base vacía y crea el usuario `replicator` y un slot físico por réplica
([`primary/replication.sh`](primary/replication.sh)); cada réplica se clona con
`pg_basebackup` en su primer arranque
([`replica/entrypoint.sh`](replica/entrypoint.sh)) y después replica en
streaming asíncrono.

## Dos pools, dos capas

Con PgBouncer hay dos pools encadenados y es fácil confundirlos:

| Pool | Dónde vive | Qué limita | Default |
|---|---|---|---|
| pgx (`DB_MAX_CONNS`) | cada réplica de la app | conexiones de esa réplica **hacia PgBouncer** | 10 por réplica |
| PgBouncer (`PGB_POOL_SIZE`) | PgBouncer | conexiones **reales a Postgres** | 10 en total |

En modo `transaction` un cliente toma una conexión real solo mientras dura una
transacción y la devuelve al terminar, así que 60 conexiones de clientes caben
en 10 reales. Cuando las 10 están ocupadas, la query espera **adentro de
PgBouncer**: para la app es una query más lenta, no una espera de su pool. Las
métricas del pool de la app quedan limpias y la fila hay que mirarla en
PgBouncer (`cl_waiting`, espera por transacción).

## E1 · Saturar conexiones, sin pooler y con PgBouncer

**Pregunta.** En la fase 1 (E7), con 5 réplicas × 10 conexiones la app pasaba
las 50 `max_connections` de Postgres y empezaba a fallar. ¿PgBouncer lo
resuelve, cuánto cuesta y cuántas conexiones reales hacen falta?

**Hipótesis.**

1. Directo se rompe igual que en la fase 1: errores con 5 réplicas, colapso con
   6.
2. Por PgBouncer, 3, 5 y 6 réplicas sirven lo mismo y sin errores, con 10
   conexiones reales siempre.
3. PgBouncer, de un solo hilo, podría pasar a ser el nuevo límite.
4. El pool óptimo es chico: la regla clásica (`núcleos × 2 + discos`) da 2–3
   conexiones para un Postgres de 1 CPU, y la ley de Little da ~3 conexiones
   ocupadas en el techo (14.000 req/s × ~0,2 ms).

**Carga.** `constant.js` a 18.000 req/s durante 30 s (por encima del techo de
~14.300), stack nuevo por corrida, mismas condiciones que el E7 de la fase 1.
"Servido" cuenta todas las respuestas, errores incluidos; la latencia con el
sistema saturado es tiempo en fila, no lentitud de Postgres.

### E1a · Directo vs PgBouncer

| Réplicas | Vía | Servido | p50 | p95 | 5xx | Rechazos en Postgres | Conexiones reales | CPU PgBouncer (máx.) |
|---|---|---|---|---|---|---|---|---|
| 3 | directo | 14.214 req/s | 7 ms | 47 ms | 0 | 0 | 30 | — |
| 5 | directo | **11.176** | 12 ms | 69 ms | **1.117** (1 réplica) | 1.131 | sin dato¹ | — |
| 6 | directo | **5.432** | 81 ms | 278 ms | **3.681** (3 réplicas) | 3.696 | sin dato¹ | — |
| 3 | PgBouncer | 13.596 | 21 ms | 57 ms | 0 | 0 | 10 | 0,32 |
| 5 | PgBouncer | 13.417 | 23 ms | 60 ms | 0 | 0 | 10 | 0,32 |
| 6 | PgBouncer | 13.263 | 26 ms | 66 ms | 0 | 0 | 10 | 0,33 |

¹ Seguramente las 50 de `max_connections`, pero no se midió: el exporter dejó de
reportar conexiones justo al llenarse Postgres (ver trampas de medición).

1. **Directo repite la fase 1.** Con 5 réplicas falla una sola (la que no
   consigue su décima conexión) y se sirve un 21 % menos; con 6 fallan varias
   y el throughput cae un 62 %.
2. **PgBouncer lo resuelve:** 0 errores con 3, 5 y 6 réplicas, siempre con 10
   conexiones reales. Con 6 réplicas sirve 2,4 veces más que directo.
3. **El costo es chico:** con 3 réplicas, donde directo todavía no se rompe,
   PgBouncer sirve un 4 % menos (13.596 contra 14.214). Es el salto extra de
   cada query. Con 5 y 6 réplicas baja otro 1–2 % (más clientes que
   atender).
4. **PgBouncer no fue el límite** (hipótesis 3 descartada a esta carga): su CPU
   llegó a 0,32–0,35 de 1, con Postgres en 1,0.
5. **La fila se mudó a PgBouncer.** Los clientes esperando llegaron a 20, 40 y
   50: exactamente `clientes − 10`. La espera promedio por transacción subió de
   1,1 a 2,6 y 3,3 ms con 3, 5 y 6 réplicas.

### E1b · ¿Cuántas conexiones reales hacen falta?

3 réplicas por PgBouncer, variando `PGB_POOL_SIZE`:

| `PGB_POOL_SIZE` | Servido | p50 | CPU Postgres (máx.) | Clientes esperando (máx.) | Espera por transacción |
|---|---|---|---|---|---|
| 2 | 9.328 req/s | 52 ms | 0,75 | 28 | 2,9 ms |
| 3 | 11.675 | 42 ms | 0,93 | 27 | 2,2 ms |
| 5 | 12.931 | 34 ms | 0,99 | 25 | 1,8 ms |
| 10 | 13.596 | 21 ms | 1,00 | 20 | 1,1 ms |

**La hipótesis 4 era incorrecta.** Con 2 conexiones Postgres no llega a usar
su CPU (0,75) y el rendimiento sigue subiendo hasta 10. Mi explicación, **sin
medir**: cada transacción retiene su conexión real también durante el ida y
vuelta de red entre PgBouncer y Postgres, y ese tiempo no usa CPU de Postgres.
La regla `núcleos × 2` supone que una conexión tomada está trabajando todo el
tiempo; con un proxy en el medio no es así, y hacen falta más conexiones para
tapar esos huecos. El número se mide, no se calcula.

### E1c · Con la mejor configuración de la fase 1

La combinación del E2 y el E3 de la fase 1 (`LB_ALGO=leastconn
TIMEOUT_SERVER=1s RETRY_ON="conn-failure response-timeout" REDISPATCH=1
CHECK_INTER=500ms SERVER_OPTS="observe layer7 error-limit 5 on-error
mark-down" READY_CHECK_DB=false DB_TIMEOUT=1s`), 6 réplicas:

| Vía | Configuración | Servido | p95 | 5xx | Réplicas marcadas DOWN |
|---|---|---|---|---|---|
| PgBouncer | default | 13.263 req/s | 66 ms | 0 | — |
| PgBouncer | mejor | 13.278 | 55 ms | 0 | 0 |
| directo | default | 5.432 | 278 ms | 3.681 | — |
| directo | mejor | 6.234 | 109 ms | 3.191 (las 6 réplicas) | 0 |

1. **Con PgBouncer no cambia nada:** esa configuración está pensada para
   réplicas que fallan o se congelan, y acá todas andan bien. Los timeouts de
   1 s nunca se dispararon (cero 504).
2. **Directo, el balanceador no salva la falta de conexiones.** Sirve un poco
   más y falla un poco menos (una corrida por caso: puede ser ruido), pero
   siguen saliendo miles de 500.
3. **`observe layer7` no sacó a nadie de la rotación.** `error-limit` cuenta
   errores **consecutivos**, y cada réplica fallaba ~1,7 % de sus requests
   intercalados con éxitos: nunca juntó 5 seguidos. Además, `leastconn`
   repartió los errores entre las 6 réplicas en vez de concentrarlos. La
   detección pasiva sirve para una réplica rota, no para una que falla de a
   ratos.

### Trampas de medición

- **`maxwait` del exporter está en segundos enteros.** `pgbouncer_exporter`
  (v0.12.1) exporta la columna `maxwait` de `SHOW POOLS` e ignora
  `maxwait_us`: con 50 clientes en fila marcó 0 todo el tiempo. El dashboard
  usa la espera promedio por transacción (`client_wait_seconds_total /
  sql_transactions_pooled_total`) en su lugar.
- **`server_in_transaction_seconds_total` no es el tiempo que se retiene la
  conexión real.** Dividido por transacciones y multiplicado por el
  throughput dio cerca de la cantidad de clientes (22–50), no algo ≤ 10. No
  sirve para aplicar Little al pool de PgBouncer.
- **El exporter de Postgres se queda ciego en silencio cuando la base se llena.**
  En las corridas directas con 5 y 6 réplicas, `pg_stat_activity_count` dejó
  de tener muestras apenas Postgres empezó a rechazar conexiones, mientras
  `up` y `pg_up` seguían en 1 y el scrape bajaba de 0,15 a 0,03 s (las
  consultas fallaban rápido). No vi la causa en sus logs (se borraron con el
  `down`); la más probable es que no consiguiera conexión. El panel de
  conexiones se corta justo cuando más importa, sin ninguna alarma.
- **Dos exporters, dos instantes.** El panel "via PgBouncer vs direct" resta
  las conexiones de PgBouncer a las de Postgres, y como cada exporter lee en un
  momento distinto la resta da −2…+4 mientras se abren conexiones. Está
  acotado en 0; un pico corto de "direct" al arrancar no es real.

**Conclusión.** Un pooler desacopla cuántos clientes tiene la base de cuántas
conexiones reales soporta: con PgBouncer la app escala en réplicas sin tocar
`max_connections`, por ~4 % de throughput. El límite sigue siendo la CPU de
Postgres, y el tamaño del pool se elige midiendo: acá 10 conexiones rindieron
más que las 2–3 que daba la regla.

## E2 · Réplicas de lectura y lag de replicación

**Pregunta.** Si las lecturas (90 % del tráfico) van a dos réplicas, ¿cuánto
se descarga el primario, cuánto atraso (lag) tienen las réplicas y qué pasa
cuando una réplica es débil o se desconecta?

**Hipótesis.**

1. A 13.000 req/s la CPU del primario baja de ~0,9 a 0,2–0,3; el throughput
   sube poco, porque el techo pasa a estar en PgBouncer o en la app.
2. Con carga normal el lag queda por debajo del milisegundo.
3. Una réplica con 0,2 CPU y 50 % de escrituras se atrasa cada vez más desde
   ~3.000 req/s: el replay es un solo proceso y compite con las lecturas.
4. Con una réplica cortada, su slot retiene WAL en el primario sin tope, y al
   volver se pone al día.

**Carga.** `constant.js`, 60 s por corrida, siempre `DB_VIA=pgbouncer` (lo
único que cambia es adónde van las lecturas), 3 réplicas de la app, stack
nuevo por variante. El lag en tiempo sale de `pg_stat_replication.replay_lag`
en el primario, muestreado cada 1 s con psql (el exporter del primario solo da
bytes). Una corrida por caso.

### E2a · Lecturas en el primario vs en las réplicas

A 13.000 req/s (10 % escrituras):

| Lecturas en | Servido | p95 | CPU primario | CPU replica1 / replica2 | Transacciones/s replica1 / replica2 | Conexiones reales |
|---|---|---|---|---|---|---|
| primario | 12.777 req/s | **55 ms** | **0,98** | 0,15 / 0,16 (solo replay) | — | 10 |
| `lab_ro` | 12.906 | **3,2 ms** | **0,37** | 0,51 / 0,53 | 5.836 / 5.898 | 10 + 10 |
| `lab_ro`, `PGB_ROUND_ROBIN=1` | 12.924 | 3,8 ms | 0,37 | 0,53 / 0,53 | 5.884 / 5.843 | 10 + 10 |
| `lab_ro`, `PGB_POOL_SIZE=5` (control) | 12.840 | 14,5 ms | 0,37 | 0,59 / 0,45 | 7.011 / 4.641 | 5 + 5 |

A 3.000 req/s todas las variantes dan ~1,3 ms de p95; la CPU del primario baja
de 0,25 a 0,12–0,15.

1. **El primario se descarga un 62 %** (0,98 → 0,37 a 13.000 req/s). Lo que
   le queda son las escrituras y el envío de WAL a las réplicas. Predije
   0,2–0,3: bajó algo menos.
2. **El throughput no cambia.** En todas las variantes k6 descartó
   iteraciones y se sirvió lo mismo (~12.800–12.900): a esta carga el techo ya
   no es Postgres. Lo que cambia es la **latencia**: con el primario en 0,98
   core las queries hacen fila; repartidas, no.
3. **El control separa dos efectos.** Leer en `lab_ro` agrega un segundo pool
   de PgBouncer: 20 conexiones reales en vez de 10. Con `PGB_POOL_SIZE=5`
   (10 en total, 5 y 5) el p95 queda en 14,5 ms: mucho mejor que 55, peor que
   3,2. Parte de la mejora de latencia viene de tener más conexiones; la baja
   de CPU del primario es toda de las réplicas.
4. **El reparto entre réplicas depende de cuántas conexiones abra PgBouncer.**
   `lab_ro = host=replica1,replica2` alterna de host por **conexión nueva**,
   no por query. Con carga el pool abre las 10 (5 y 5) y el reparto es parejo;
   con pool 5 queda 3 y 2, y las transacciones dan justo 60/40. A 500 req/s
   solo abre 3 conexiones (2 y 1) y el reparto es ~2:1. `server_round_robin=1`
   rota entre las conexiones ya abiertas, así que no cambia nada de eso.
5. **El lag es de milisegundos, no de microsegundos.** `replay_lag` tuvo
   mediana 1–2,7 ms y máximo ~13 ms (un pico de 43 ms); en bytes, nunca más de
   1,9 KB. La hipótesis 2 queda corta en un orden de magnitud, pero la
   conclusión práctica es la misma: con carga normal una réplica está
   "casi al día".
6. **Reproducir no es gratis:** sin leer nada, cada réplica gasta 0,08 core a
   3.000 req/s y 0,16 a 13.000 solo aplicando el WAL del 10 % de escrituras.

### E2b · Réplicas débiles y muchas escrituras

`WRITE_RATIO=0.5`, réplicas limitadas con `REPLICA_CPUS`. "Primario" es el
control: las réplicas solo reproducen WAL.

| CPU réplicas | Lecturas en | Objetivo | Servido | p95 | CPU réplica (máx.) | `replay_lag` p50 / máx. |
|---|---|---|---|---|---|---|
| 0,2 | primario | 1.000 | 998 req/s | 2,1 ms | 0,13 | 1,0 / 4,9 ms |
| 0,2 | primario | 3.000 | 2.982 | 5,0 ms | 0,18 | 2,3 / 41 ms |
| 0,2 | primario | 6.000 | 5.912 | 97 ms | 0,18 | 2,6 / 16 ms |
| 0,2 | `lab_ro` | 1.000 | 999 | 1,9 ms | 0,14 | 0,9 / 3,6 ms |
| 0,2 | `lab_ro` | 3.000 | 2.985 | 4,3 ms | 0,20 | 2,3 / 41 ms |
| 0,2 | `lab_ro` | 6.000 | 5.953 | 56 ms | 0,20 | 3,5 / 97 ms |
| 0,05 | primario | 3.000 | 2.980 | 2,8 ms | 0,05 | 2,8 / 195 ms |
| 0,05 | primario | 6.000 | 5.929 | 17 ms | 0,05 | 3,8 / 403 ms |
| 0,05 | `lab_ro` | 3.000 | **1.326** | **5,4 s** | 0,05 | 99 / 1.355 ms |
| 0,05 | `lab_ro` | 6.000 | **1.357** | **5,5 s** | 0,05 | 119 / 1.396 ms |

1. **La hipótesis 3 era incorrecta.** Con 0,2 CPU y lecturas encima, la
   réplica llega a su tope (0,20) a 6.000 req/s y aun así el lag no se
   acumula: mediana 3,5 ms. Los máximos de ~95 ms coinciden con el
   throttling de CFS: 0,2 CPU son 20 ms de cuota cada 100 ms, y cuando se
   agota la réplica se congela hasta el período siguiente.
2. **El primario se trabó antes que las réplicas.** A 6.000 req/s (~3.000
   inserts/s) el p95 saltó a 17–97 ms según la corrida, con su CPU en solo
   0,5–0,7. No es CPU; mi sospecha, **sin medir**, es el flush del WAL en cada
   commit con 10 conexiones.
3. **Para encontrar el límite del replay bajé a 0,05 CPU.** Solo
   reproduciendo, las réplicas siguen al día (mediana 3,8 ms, picos de
   400 ms): aplicar ~3.000 inserts/s cuesta menos de 0,05 core.
4. **Con lecturas en réplicas de 0,05 CPU se cae toda la app**, no solo las
   lecturas: se sirven ~1.300 req/s con p95 de 5,4 s, y a 6.000 fallan 48 de 87.000
   requests. Las escrituras caen igual, porque los VUs de k6 quedan tomados
   por lecturas lentas. El lag sube (mediana ~100 ms, máximo 1,4 s) pero
   tampoco se dispara. **Una réplica débil rompe la latencia de lectura mucho
   antes que la replicación**, y como la app no tiene fallback al primario,
   arrastra todo.

### E2c · Una réplica desconectada

3.000 req/s con lecturas en `lab_ro`. A los 40 s se corta replica2 (se vacía
`primary_conninfo` y se recarga la configuración: la réplica sigue viva y
atendiendo lecturas) y a los 160 s se reconecta.

| | Antes | Al final del corte (120 s) | 2 s después de reconectar |
|---|---|---|---|
| Slot `replica2` | activo | inactivo | activo |
| WAL retenido por el slot | 0 B | **7,1 MB** (~59 KB/s, lineal) | 0 B |
| Tiempo desde el último replay | 0,01 s | **120 s** | 0,00 s |
| Filas que le faltan a replica2 | 0 | **~36.000** | 0 |
| Errores HTTP | 0 | 0 | 0 |

1. **El slot hace su trabajo, y ese es el riesgo.** El primario guarda todo el
   WAL que replica2 no recibió, a ~59 KB/s con ~300 inserts/s, sin tope:
   `max_slot_wal_keep_size` es -1 (ilimitado) por defecto. Una réplica caída
   un fin de semana llena el disco del primario.
2. **Ponerse al día tardó menos de 2 s** para 120 s de atraso: reproducir
   7 MB de WAL es poco trabajo.
3. **Las lecturas viejas no dan error.** Durante el corte la mitad de las
   lecturas fue a una réplica con 2 minutos de atraso y todo respondió 200.
   k6 no lo puede ver (solo lee ids que existen desde el principio): una
   lectura de algo recién escrito habría dado 404. Eso es el E3.

### Trampas de medición

- **`pg_replication_lag_seconds` da 0 con la réplica cortada.** El exporter lo
  calcula comparando lo recibido con lo reproducido en la réplica; si no
  recibe nada, no hay diferencia. El dashboard usa el tiempo desde el último
  replay (`pg_replication_last_replay_seconds`), que sí crece (aunque también
  crece con el primario sin escrituras).
- **El lag en bytes desaparece con la réplica desconectada:** la fila de
  `pg_stat_replication` deja de existir. El WAL retenido por el slot es el que
  lo muestra.
- **Picos de lag por CFS, no por atraso.** Con una réplica limitada por CPU,
  el lag salta a casi un período de CFS (100 ms) y vuelve a 0. Mirar la
  mediana o la tendencia, no el máximo.
- **El reparto de `lab_ro` engaña a poca carga.** Con pocas conexiones abiertas
  una réplica recibe el doble que la otra; no es un problema de
  `server_round_robin`.
- **Un pico de bytes sin explicar.** En una corrida (0,05 CPU, solo replay,
  3.000 req/s) Prometheus marcó un máximo de 9,5 MB de lag que las muestras
  de psql cada 1 s no vieron (máximo 195 ms). No lo investigué.

**Conclusión.** Las réplicas sacan las lecturas del primario (−62 % de CPU) y
con carga normal están a milisegundos. El riesgo no es que se atrasen solas:
el replay es barato. Es que una réplica débil arrastra la latencia de toda la
app, que una caída retiene WAL en el primario sin tope, y que una réplica
atrasada sirve datos viejos sin avisar.

## E3 · Leer lo que uno acaba de escribir

**Pregunta.** Con lecturas en réplicas asíncronas, un cliente que escribe y
enseguida lee lo que escribió, ¿lo encuentra? Y si no, ¿cuánto cuesta
garantizarlo?

**Hipótesis.**

1. Leyendo enseguida, entre el 5 y el 30 % de las lecturas no encuentra el
   dato (el lag mediano de E2 es 1–3 ms y la vuelta HTTP ~0,5 ms). Con 50 ms
   de espera, ~0 %.
2. Con un token LSN (E3b), 0 fallas, a cambio de una query más por escritura
   y de lecturas que van al primario.
3. Con `remote_apply` y `ANY 1` siguen apareciendo fallas: el commit espera a
   una réplica y la lectura puede caer en la otra. Con `ANY 2`, 0 fallas, pero
   una réplica caída frena todas las escrituras.

**Carga.** [`load/ryw.js`](load/ryw.js): cada iteración hace `POST /items` y,
`READ_DELAY_MS` después, `GET /items/{id}` del ítem recién creado. Un 404 es
una lectura que no vio su propia escritura. 1.000 pares/s durante 45 s,
lecturas en `lab_ro`, `DB_VIA=pgbouncer`. Una corrida por caso.

### Tres formas de garantizarlo

| | Cómo | Quién paga |
|---|---|---|
| Esperar antes de leer | el cliente espera N ms | nadie, pero no garantiza nada: adivina el lag |
| Token LSN (`READ_YOUR_WRITES=lsn`) | la app compara posiciones del WAL | algunas lecturas van al primario |
| Replicación sincrónica (`remote_apply`) | el commit espera a que la réplica aplique | cada escritura, y la disponibilidad del primario |

**El token LSN.** El LSN es una posición en el WAL, el registro de cambios
que el primario manda a las réplicas. Después de cada INSERT la app pide
`pg_current_wal_lsn()` al primario y se lo devuelve al cliente en una cookie
`min_lsn`. Cuando el cliente lee con esa cookie, la app pregunta a la réplica
si ya aplicó hasta ahí (`pg_last_wal_replay_lsn() >= min_lsn`); si no, lee del
primario y suma 1 a `db_read_fallbacks_total`. El LSN se pide **después** del
commit: uno tomado dentro del INSERT queda antes del registro de commit, y una
réplica que llegó hasta ahí todavía no ve la fila.

**`remote_apply`.** `synchronous_standby_names` dice a qué réplicas espera
cada commit (`ANY 1 (...)`: a cualquiera; `ANY 2 (...)`: a las dos) y
`synchronous_commit` hasta qué punto: `on` espera a que el WAL esté en el
disco de la réplica, `remote_apply` a que esté **aplicado**, que es lo que hace
falta para que una lectura lo vea.

### E3a · Sin garantía

| Espera antes de leer | Lee lo propio |
|---|---|
| 0 ms | **1,6 %** |
| 1 ms | 22 % |
| 5 ms | 99,2 % |
| 50 ms | 99,98 % (7 fallas) |
| 0 ms, replica2 cortada | 1,0 % |

1. **La hipótesis 1 se quedó muy corta:** leyendo enseguida falla el 98 %, no
   el 5–30 %. La lectura llega a la réplica ~0,5 ms después del commit, y la
   réplica tarda más que eso en recibir y aplicar el WAL casi siempre. El lag
   "de milisegundos" de E2 es enorme comparado con un cliente rápido.
2. **Esperar funciona casi siempre, pero no siempre.** Con 50 ms todavía
   fallaron 7 de 44.800: los picos de lag existen y una espera fija no los
   cubre.

### E3b · Token LSN

| Espera antes de leer | Lee lo propio | Lecturas al primario |
|---|---|---|
| 0 ms | **100 %** | 95 % |
| 1 ms | 100 % | 64 % |
| 5 ms | 100 % | 0,5 % |
| 50 ms | 100 % | 0 % |
| 0 ms, replica2 cortada | 100 % | 94 % |

Costo, contra E3a con espera 0: escritura mediana 3,0 → 3,3 ms (la query del
LSN), lectura mediana 0,33 → 0,61 ms (la verificación y los fallbacks).

1. **Siempre correcto, y el costo se ajusta solo al lag:** el cliente que lee
   enseguida termina en el primario; el que lee 5 ms después, casi nunca. Con
   una réplica cortada no hay lecturas viejas: sus lecturas van al primario.
2. **La contracara:** si los clientes leen siempre enseguida, el 95 % de esas
   lecturas vuelve al primario, que es justo lo que las réplicas venían a
   evitar. El token sirve cuando la lectura de lo propio es una parte chica del
   tráfico.
3. **La primera versión tenía un bug que solo aparecía con réplicas reales.**
   Verificaba y leía en una sola query
   (`SELECT pg_last_wal_replay_lsn() >= $2, i.* FROM ...`) y fallaba el 1,4 %.
   Postgres toma el snapshot (qué filas ve el statement) al **empezar**, y la
   función se evalúa **después**: si la réplica aplicaba el commit entre esos
   dos momentos, la función decía "al día" con una foto anterior al commit. La
   versión final manda dos statements en un `pgx.Batch`: en READ COMMITTED cada
   statement toma su propia foto, así que la lectura ve todo lo que la
   verificación vio aplicado. El batch va en un solo viaje de red y en una sola
   conexión, así que por `lab_ro` las dos queries caen en la misma réplica.

### E3c · Replicación sincrónica

La app sin garantía (`READ_YOUR_WRITES=off`), espera 0, `PG_SYNC_COMMIT=remote_apply`.
"Corte" es replica2 desconectada 20 s en medio de la corrida.

| `PG_SYNC_STANDBYS` | Lee lo propio | Escritura mediana / p95 | Fallas HTTP |
|---|---|---|---|
| (asíncrono, E3a) | 1,6 % | 3,0 / 6,1 ms | 0 |
| `ANY 1 (replica1, replica2)` | **83 %** | 5,4 / 16 ms | 0 |
| `ANY 1`, con corte | 76 % | 5,1 / 13 ms | 0 |
| `ANY 2 (replica1, replica2)` | **100 %** | 5,8 / 20 ms | 0 |
| `ANY 2`, con corte | — | 6,2 ms / **18,4 s** (máx. 20,3 s) | **6.913** |

1. **Cada escritura tarda casi el doble** (3,0 → 5,8 ms): espera a que la
   réplica reciba, aplique y avise.
2. **`ANY 1` no alcanza** (hipótesis 3 confirmada, con más fallas de las que
   esperaba: 17 %). Durante el corte empeora a 76 %, porque replica2 sigue
   atendiendo lecturas con datos cada vez más viejos.
3. **`ANY 2` garantiza la lectura y ata el primario a las dos réplicas.**
   Durante el corte las escrituras quedaron colgadas los 20 s enteros y se
   descartaron 17.000 iteraciones.
4. **Y tiró también las lecturas.** Fallaron 3.913 POST y **3.000 GET**,
   aunque las réplicas tenían los datos. `/readyz` hace ping al primario por el
   camino de escritura, que estaba trabado detrás de los commits en espera: a
   los 3 s del corte las tres apps empezaron a fallar su readiness (está en los
   logs) y siguieron así hasta la reconexión. HAProxy las sacó de la rotación
   (lo infiero: sus logs no llegan a Loki). Una réplica caída se volvió una
   caída total.
5. **Un error que no es un error.** Cuando un cliente cancela una escritura
   colgada, Postgres registra *"canceling wait for synchronous replication due
   to user request"*: el commit **ya está hecho** en el primario, solo se dejó
   de esperar a la réplica. El cliente recibe un error por algo que se guardó, y
   si reintenta, duplica el ítem.

### Trampas de medición

- **El orden snapshot/función** (E3b, punto 3): una sola query no puede
  verificar el replay y leer con una foto posterior a esa verificación.
- **`make obs-up` no ve los logs de la fase.** Es otro proyecto de Compose,
  con sus propios volúmenes. Para revisar los logs de una corrida ya bajada hay
  que levantar el Loki del proyecto de la fase
  (`podman compose -f 02_database/compose.yaml up -d --no-deps loki`).
- **Los logs de HAProxy no llegan a Loki**, así que los DOWN de los servidores
  no quedan registrados; solo se ven los fallos de readiness de la app.

**Conclusión.** Con réplicas asíncronas, leer lo propio falla casi siempre si
se lee enseguida: no es un caso raro, es el caso normal. Garantizarlo se paga
en algún lado: el token LSN lo cobra en lecturas que vuelven al primario, y
solo cuando hace falta; `remote_apply` lo cobra en cada escritura y, peor, en
disponibilidad: con `ANY 2` una réplica caída frenó las escrituras y, por el
readiness check, también las lecturas. Por eso conviene garantizarlo solo
donde importa (lo propio del usuario) y aceptar lecturas viejas en el resto.

## E4 · Failover automático con Patroni

**Pregunta.** Si el primario muere o se congela, ¿cuánto tiempo pasa sin
escrituras, se pierde alguna escritura confirmada, y puede haber dos primarios
a la vez?

![Failover con Patroni](diagrams/failover.svg)

Fuente en [`diagrams/failover.d2`](diagrams/failover.d2). Tres nodos
Postgres, cada uno con su agente Patroni, y un etcd de tres nodos. El primario
es el nodo que tiene la clave líder en etcd: la renueva cada `loop_wait`
(10 s) y vence a los `ttl` (30 s). Si vence, las réplicas compiten por tomarla
y la que gana se promueve. `pg-haproxy` pregunta a la API REST de cada nodo
(`:8008/primary`, 200 solo en el líder) y manda ahí las conexiones de `lab`.
PgBouncer apunta a `pg-haproxy`.

```bash
podman build --format docker -t sdlab/patroni:dev 02_database/patroni
make up PHASE=02_database/patroni DB_READ_VIA=pgbouncer/lab_ro
make load PHASE=02_database/patroni LOAD_SCRIPT=failover.js RATE=300 DURATION=2m WRITE_RATIO=0.5 RUN_ID=e4a-1
podman exec lab-02-patroni-pg2-1 patronictl -c /etc/patroni.yml list
```

**Hipótesis.**

1. Sin escrituras durante ~`ttl` (30 s): lo que tarda en vencer la clave.
2. Con replicación asíncrona se pueden perder escrituras confirmadas (como
   mucho `maximum_lag_on_failover`, 1 MB), aunque con un lag de milisegundos
   probablemente ninguna.
3. Con `READY_CHECK_DB=true` las lecturas también caen (el acople de E3c),
   aunque las réplicas sigan sanas.
4. Un primario congelado que despierta acepta escrituras unos instantes antes
   de enterarse de que perdió la clave: un split brain corto, porque no hay
   watchdog.

**Carga.** [`load/failover.js`](load/failover.js): 300 req/s durante 2 min,
mitad `GET` a 100 ítems sembrados y mitad `POST` con `name = RUN_ID` y un
`value` único. Cada 201 escribe `ACK id value ts` en la salida de k6. Al
final cruzo los pares `(id, value)` confirmados con las filas de ese `RUN_ID`
en el primario nuevo: **perdidas** son las confirmadas que no están,
**fantasmas** las que están sin confirmación. Timeout de 10 s por request.
Lecturas en `lab_ro`. La falla llega a los 30 s del primer ACK. Un script
consulta `/cluster` de Patroni y las métricas de `pg-haproxy` cada ~1,3 s, así
que los tiempos tienen esa resolución. Una corrida por caso.

### E4a · Matar al primario

`podman kill` del líder. Tiempos desde el kill:

| | `READY_CHECK_DB=true` | `=false` |
|---|---|---|
| `pg-haproxy` saca al primario | +4,3 s | +4,1 s |
| la clave vence en etcd | +28,7 s | +28,2 s |
| réplica promovida | +31,3 s | +30,7 s |
| `pg-haproxy` la pone en rotación | +32,6 s | +32,0 s |
| **vuelven las escrituras** | **+45 s** | **+45 s** |
| escrituras fallidas | 6.336 | 4.566 |
| **lecturas fallidas** | **~5.600** | **0** |
| perdidas / fantasmas | 0 / 0 de 10.652 | 0 / 0 de 11.238 |

1. **La caída fue de 45 s, no de 30.** La promoción llegó cuando se esperaba
   (hipótesis 1), pero las escrituras tardaron 13 s más. Es
   `server_login_retry` de PgBouncer (15 s por defecto): cuando falla un login
   al servidor, PgBouncer guarda el error y rechaza todos los logins nuevos
   durante 15 s sin intentar conectarse (*"server login has been failing,
   cached error"*). El último login fallido fue justo antes de la promoción,
   así que el primario nuevo quedó inalcanzable hasta +45 s.
2. **0 escrituras perdidas** (hipótesis 2): con un lag de milisegundos, todo
   lo confirmado ya estaba en la réplica que ganó. El riesgo sigue ahí si el
   lag crece, como en E2b.
3. **El acople tiró las lecturas** (hipótesis 3). Los pings de `/readyz`
   pasan por el mismo PgBouncer y recibían el error guardado. Las tres apps
   fallaron su readiness y HAProxy las sacó a todas: los 503 de esa corrida
   vienen de HAProxy sin servidores. Con `READY_CHECK_DB=false` las lecturas
   siguieron por `lab_ro` sin una falla, y las escrituras recibieron 500 de la
   app.
4. **Las escrituras en vuelo durante el kill quedaron colgadas** hasta el
   timeout de 10 s del cliente (668 y 1.000 status 0). Cada una ocupó un VU, y
   k6 descartó 2.086 y 4.529 iteraciones.

### E4b · Congelar al primario

`podman pause` del líder durante 60 s (el proceso sigue vivo pero no corre) y
después `unpause`. `READY_CHECK_DB=false`.

| Desde la pausa | |
|---|---|
| `pg-haproxy` saca al primario y corta sus sesiones | +4,1 s |
| la clave vence | +20,6 s |
| réplica promovida / en rotación | +23,1 / +24,4 s |
| vuelven las escrituras | ~+34 s |
| `unpause`: el viejo vuelve como réplica (`pg_rewind`) | +61,8 → +67,3 s |
| perdidas / fantasmas | 0 / 0 de 12.923 |

1. **La clave venció antes que en E4a** (+20,6 s), porque el líder la había
   renovado ~10 s antes de la pausa. Lo que manda es cuándo fue la última
   renovación, no el momento de la falla.
2. **Por el camino normal no hubo split brain.** `pg-haproxy` ya había
   cortado las sesiones al nodo congelado (`on-marked-down
   shutdown-sessions`) y nunca lo volvió a poner en rotación: al despertar,
   su `/primary` ya no respondía 200.
3. Las escrituras volvieron ~10 s después de la promoción, igual que en E4a.
   Es consistente con `server_login_retry`, pero en esta corrida no lo
   confirmé en los logs.

**Variante: un cliente directo al nodo congelado.** Un loop de `psql` desde
otro contenedor inserta directo en el líder cada 0,2 s (conexión nueva por
INSERT, timeout de 3 s) mientras lo congelo 40 s.

| Momento | Qué devolvió |
|---|---|
| antes de la pausa | `INSERT`, `pg_is_in_recovery = false` |
| durante la pausa | timeout de conexión |
| **0,5 s antes del `unpause`** | **`INSERT` id 50292, `pg_is_in_recovery = false`** (tardó 526 ms) |
| +0,3 a +1,6 s | conexión rechazada, *"the database system is starting up"* |
| +1,9 s | *"cannot execute INSERT in a read-only transaction"* |

**La hipótesis 4 se confirmó, pero solo por fuera de `pg-haproxy`.** La
conexión quedó en la cola del kernel durante la pausa y se atendió apenas el
proceso volvió a correr. Postgres hizo commit como primario y el cliente
recibió el id. En el log de Patroni de ese nodo se ve la carrera: al
despertar lee la clave de su caché (*"Lock owner: pg1; I am pg1"*), intenta
renovarla en etcd, falla y recién ahí se degrada (*"Demoting self
(immediate-nolock)"*), unos 0,2 s después de ese commit. Cuando volvió como
réplica, `pg_rewind` descartó la fila: **una escritura confirmada y perdida**,
que no está en el primario nuevo.

### E4c · El primario muerto vuelve

`podman start` del nodo matado en E4a, con el cluster ya en el timeline 7.

| Desde el start | |
|---|---|
| Patroni lo ve como réplica detenida | +1,5 s |
| `pg_rewind` desde el primario nuevo | 1,2 s |
| **en `streaming`, timeline 7** | **+4,9 s** |

**El rewind hizo falta aunque no se perdió ninguna escritura.** Antes de
reincorporarlo, Patroni corre una recuperación de crash, y esa recuperación
escribe su propio checkpoint. Ese registro no existe en el primario nuevo, así
que los historiales divergen y hay que rebobinar. Sin `use_pg_rewind` (que
además necesita `wal_log_hints`), el nodo tendría que clonarse entero.

### E4d–f · Variantes

Mismo script y carga, `READY_CHECK_DB=false` para medir solo el camino de
escritura. TTL y `synchronous_mode` son configuración dinámica de Patroni (en
etcd) y se cambian en caliente:

```bash
podman exec lab-02-patroni-pg1-1 patronictl -c /etc/patroni.yml edit-config --force -s ttl=20 -s loop_wait=2 -s retry_timeout=4
podman exec lab-02-patroni-pg1-1 patronictl -c /etc/patroni.yml edit-config --force -s synchronous_mode=true
```

**Kill del líder**, tiempos desde el kill:

| | E4a (base) | E4d `PGB_LOGIN_RETRY=1` | E4e + `ttl=20 loop_wait=2` | E4f + `synchronous_mode` |
|---|---|---|---|---|
| la clave vence | +28,2 s | +22,7 s | +18,9 s | +21,2 s |
| réplica promovida | +30,7 s | +24,0 s | +21,5 s | +27,8 s |
| en `pg-haproxy` | +32,0 s | +26,6 s | +22,8 s | +29,3 s |
| **vuelven las escrituras** | **+45 s** | **~+26 s** | **~+25 s** | **~+30 s** |
| escrituras fallidas | 4.566 | 1.711 | 1.627 | 2.260 |
| perdidas / fantasmas | 0 / 0 | 0 / 0 | 0 / 0 | 0 / 0 |

E4e y E4f mantienen `PGB_LOGIN_RETRY=1`.

**E4d · `server_login_retry` en 1 s.** Las escrituras volvieron apenas
`pg-haproxy` puso al primario nuevo en rotación: desaparecieron los 13 s de
E4a. La contracara: durante la caída PgBouncer reintenta y los clientes
esperan en su cola en vez de recibir un error rápido. Fallaron menos
escrituras (1.711 contra 4.566) pero 1.000 fueron timeouts de 10 s, y k6
descartó las mismas ~4.500 iteraciones por VUs ocupados.

**E4e · TTL corto.** Pedí `ttl=10` y **Patroni lo subió a 20 sin decirlo**:
el mínimo es 20 s, `show-config` siguió mostrando 10 y el único rastro es un
*"ttl=10 can't be smaller than 20, adjusting..."* en el log de cada nodo. Lo
que corrió fue `ttl=20 loop_wait=2`. La promoción llegó ~3 s antes que en
E4d. La ganancia real es la previsibilidad: la clave vence entre
`ttl − loop_wait` y `ttl` después de la última renovación, es decir entre 20 y
30 s con la base y entre 18 y 20 s con esta variante.

El costo de un TTL corto son los failovers por congelamientos breves (una
pausa larga de GC, una VM migrando). Congelé al líder con carga:

| | `ttl=20 loop_wait=2` | `ttl=30 loop_wait=10` |
|---|---|---|
| pausa de 19 s | sin failover, escrituras de vuelta a +21 s, **2 fantasmas** | — |
| pausa de 22 s | **failover** a +21,7 s, el viejo vuelve con rewind; escrituras a +24 s | sin failover; escrituras a +25 s, **3 fantasmas** |

1. **Con el mínimo de 20 s, el margen es chico:** el TTL corto tolera
   congelamientos de hasta ~18 s, la base de hasta ~20. Ante un congelamiento
   de 22 s la caída fue casi la misma con failover y sin él. El failover solo
   sumó un rewind.
2. **Los fantasmas son INSERTs que esperaban en el nodo congelado.** El
   cliente cortó a los 10 s y recibió un error, pero las filas se crearon 30 ms
   después del `unpause`: Postgres hizo commit igual. Cuando hubo failover no
   aparecieron, porque esos commits del nodo viejo se fueron con el rewind. Es
   el mismo *error que no es un error* de E3c: si el cliente reintenta, duplica.

**E4f · `synchronous_mode`.** Patroni elige una réplica sincrónica
(`synchronous_standby_names = pg1`, `synchronous_commit = on`) y solo deja
promover a esa réplica. Repetí E4b-direct, el `psql` directo al líder
congelado 40 s:

| Momento | Qué devolvió |
|---|---|
| antes de la pausa | `INSERT`, `pg_is_in_recovery = false` |
| durante la pausa | timeout de conexión |
| 0,2 s antes del `unpause` | *"terminating connection due to immediate shutdown command"* |
| +2,1 s | *"cannot execute INSERT in a read-only transaction"* |

**El split brain de E4b desaparece.** Al despertar, el INSERT en espera hizo
commit local, pero ya no tenía réplica sincrónica que lo confirmara. Quedó
trabado en esa espera, Patroni se degradó con `immediate shutdown` y el
cliente recibió un error en lugar del id. 0 perdidas, 0 fantasmas.

El costo, en el kill con carga:

1. **Más latencia:** la mediana de todos los requests (lecturas y escrituras)
   pasó de 0,99 a 1,65 ms. Cada commit espera a que la réplica lo tenga en
   disco.
2. **La promoción llegó 6,6 s después de que venció la clave**, contra
   1,3–2,6 s en las asíncronas. En el log de pg2 se ve que notó el vencimiento
   en su ciclo siguiente (~5 s después) y que gastó 2 s intentando consultar
   al líder muerto antes de promoverse. Con una sola corrida no puedo separar
   si es `synchronous_mode` o la fase del ciclo en que cayó el kill.
3. **El riesgo de E3c sigue ahí:** si la réplica sincrónica también cae, las
   escrituras esperan (`synchronous_mode_strict`) o Patroni sigue sin
   sincronía (el default, `strict` apagado) y la garantía se pierde justo en
   ese momento.

### Trampas de medición

- **Comparar solo cantidades esconde pérdidas.** Si se pierde una escritura
  y aparece un fantasma, los totales coinciden. Por eso cruzo pares
  `(id, value)`, y no ids solos: la secuencia de la identidad se replica en
  saltos de 32, así que dos primarios a la vez pueden repartir el mismo id a
  filas distintas.
- **`WRITE_RATIO` llega de la k6 base con 0,1** y pisa el default de 0,5 del
  script: hay que pasarlo explícito.
- **Los tiempos de failover dependen de cuándo fue la última renovación de
  la clave**, no solo del `ttl`: entre E4a y E4b la promoción varió 8 s con la
  misma configuración.
- **Una corrida por caso**, con resolución de ~1,3 s en la línea de tiempo.
- **`patronictl show-config` muestra lo que se pidió, no lo que corre.**
  Patroni ajusta en silencio los valores fuera de rango (E4e); hay que mirar
  el log o el TTL del lease en etcd (`etcdctl lease timetolive`).
- **La configuración dinámica vive en etcd**, en sus volúmenes: un
  `make down` no la resetea. Hay que volverla atrás con `edit-config`.

**Conclusión.** Patroni promovió en 23–31 s sin perder ninguna escritura por
el camino normal, pero la caída que ve el cliente fue más larga que la
promoción: PgBouncer siguió rechazando logins otros 10–14 s por un error que
había guardado. El readiness atado a la base convirtió la caída de escrituras
en una caída total, igual que en E3c. Lo más importante: sin watchdog ni
fencing, la única protección contra dos primarios es que todo el tráfico pase
por `pg-haproxy`. Un cliente que llegó directo al nodo congelado logró hacer
commit como primario y perdió esa escritura en el rewind.

Las variantes dicen qué perilla mueve qué. `server_login_retry` en 1 s
recupera los 13 s que agregaba PgBouncer. Bajar el TTL rinde poco, porque
Patroni no acepta menos de 20 s. `synchronous_mode` cierra el split brain del
nodo congelado, a cambio de latencia en cada escritura.

## E5 · Índices bajo carga

**Pregunta.** ¿Cuánto cambia un índice una consulta real, cuánto cuesta
crearlo con la base en uso, y cuánto encarece cada escritura?

**La consulta.** `GET /items?name=X&limit=20` hace
`SELECT ... WHERE name = $1 ORDER BY created_at DESC LIMIT $2`: los últimos
20 de un nombre, por el pool de lectura. Sin índice, Postgres lee la tabla
entera, filtra y ordena. Con `(name, created_at DESC)` salta a ese nombre y
lee las primeras 20 entradas, que ya están en orden.

```bash
make up PHASE=02_database DB_VIA=pgbouncer READY_CHECK_DB=false
podman exec -i lab-02-database-postgres-1 psql -U lab -d lab -v rows=1000000 < 02_database/indexes/seed.sql
make load PHASE=02_database LOAD_SCRIPT=indexes.js RATE=10 DURATION=1m
podman exec lab-02-database-postgres-1 psql -U lab -d lab -c "create index concurrently items_name_created_idx on items (name, created_at desc)"
```

[`indexes/seed.sql`](indexes/seed.sql) reemplaza la tabla por `rows` filas
con 10.000 nombres (`user-0` a `user-9999`), unas 100 filas por nombre con
1 M. El dashboard tiene una fila *Indexes (items)*: seq scans contra index
scans, filas leídas, bloques fuera de `shared_buffers` y tamaño de tabla e
índices.

**Hipótesis.**

1. Sin índice, ~50 ms por consulta con 1 M filas, y Postgres en 1,0 de CPU con
   unas pocas decenas de req/s. Con índice, < 1 ms y miles de req/s.
2. `CREATE INDEX` frena todas las escrituras mientras construye.
   `CONCURRENTLY` no las frena, pero tarda más.
3. Cada índice encarece el INSERT, así que el techo de escrituras baja con
   cada uno.

**Carga.** [`load/indexes.js`](load/indexes.js), 60 s por corrida,
`DB_VIA=pgbouncer`, lecturas en el primario y **`READY_CHECK_DB=false`**.
Con el readiness atado a la base, a 40 req/s sin índice hubo 41 % de fallas,
y las 881 fueron 5xx de HAProxy: las consultas lentas ocupaban PgBouncer, los
pings de `/readyz` fallaban detrás de ellas y HAProxy sacaba a las apps (el
acople de E3c y E4a). La app no devolvió ningún error. Una corrida por caso.

### E5a · Leer por nombre, sin índice y con índice

| | 1 M filas (57 MB) | 10 M filas (575 MB) |
|---|---|---|
| `EXPLAIN ANALYZE` sin índice | 17,6 ms, seq scan paralelo | ~1 s, 67.000 bloques fuera de `shared_buffers` |
| **techo sin índice** | **~15,5 req/s** | **~1,1 req/s** |
| construir el índice (sin carga) | 1,2 s | 14,8 s (386 MB) |
| `EXPLAIN ANALYZE` con índice | 0,15 ms, 23 bloques | 0,07 ms en caché (25 bloques), 11,8 ms recién creado |
| **techo con índice** | **~9.400 req/s** | **~6.950 req/s** |
| lectura mediana / p95 con índice | 0,27 / 0,36 ms (200 req/s) | 0,30 / 0,56 ms (1.000 req/s) |

1. **La hipótesis 1 se quedó corta por los dos lados.** Sin índice, la
   consulta costó 17,6 ms, pero el seq scan usa tres procesos en paralelo, así
   que con 1 core el techo fue 15,5 req/s. Con índice el techo fue 600 veces
   más alto. El cuello pasó a ser la CPU de Postgres atendiendo miles de
   consultas baratas, no el índice.
2. **Sin índice, pasar el techo no da errores, da cola.** A 20 req/s el p95
   fue 10 s, y a 40 req/s 32 s, con 0 fallas: el modelo abierto de k6 sigue
   mandando, las consultas esperan en PgBouncer y la latencia crece sin
   límite.
3. **Con 10 veces más filas, sin índice todo es 14 veces peor; con índice,
   casi lo mismo.** El índice convierte una consulta proporcional al tamaño
   de la tabla en una proporcional al resultado (20 filas). El techo con
   índice bajó un 26 %: tabla (575 MB) más índice (386 MB) ya no entran en los
   512 MB del contenedor, y algunas lecturas salen de la caché.

### E5b · Crear el índice con la base en uso

Solo escrituras a 300 req/s durante 120 s (90 s con 1 M); el índice se crea a
los 30 s. Cada 0,2 s cuento las sesiones esperando un lock en
`pg_stat_activity`. La carga de solo escrituras no depende del índice, así
que lo único que cambia es la construcción.

| | Duración | Sesiones esperando el lock | POST p99 / máx. | Iteraciones descartadas |
|---|---|---|---|---|
| 1 M, `CREATE INDEX` | 3,4 s | 10 | 2,4 s / 3,5 s | 539 |
| 1 M, `CONCURRENTLY` | 3,7 s | 0 | 57 ms / 348 ms | 31 |
| 10 M, `CREATE INDEX` | 20,1 s | 10 | **18,3 s / 20,1 s** | **5.525** |
| 10 M, `CONCURRENTLY` | 26,8 s | 0 | 60 ms / 233 ms | 15 |

**Qué hace cada uno.** `CREATE INDEX` toma un lock `SHARE` durante toda la
construcción: las lecturas siguen, las escrituras esperan. Hace una sola
pasada por la tabla y, si falla, no deja nada. `CREATE INDEX CONCURRENTLY`
toma un lock que no frena escrituras. Primero registra el índice como "no
listo", así las escrituras nuevas lo empiezan a mantener; espera a las
transacciones abiertas, construye en una pasada, agrega en una segunda lo que
entró mientras tanto, y recién ahí lo marca válido. Cuesta más trabajo, una
transacción larga lo hace esperar, no corre dentro de un `BEGIN`, y si falla
queda un índice `INVALID` que no sirve para leer pero se actualiza en cada
escritura: hay que borrarlo a mano.

1. **El común frenó todas las escrituras durante toda la construcción**
   (hipótesis 2). Con 10 M fueron 20 s. Los 500 VUs de k6 se agotaron en menos
   de 2 s y las 5.525 iteraciones siguientes ni se mandaron. Un cliente real
   con timeout habría recibido errores.
2. **Las sesiones bloqueadas fueron siempre 10: el pool de PgBouncer.** Las
   escrituras trabadas ocupan todas sus conexiones al servidor, así que
   cualquier otra consulta por ese pool, lecturas incluidas, también queda
   esperando aunque el lock no la frene.
3. **`CONCURRENTLY` no frenó nada** y tardó solo un 9–33 % más. En la primera
   versión del experimento, con lecturas sin índice saturando la CPU, tardó
   11–13 s contra 2–3 s del común: sus dos pasadas compiten por la misma CPU.

### E5c · Lo que cuesta cada índice al escribir

Solo escrituras, 45 s, con 0, 1 y 3 índices secundarios: `(name, created_at
DESC)`, más `(value)` y `(created_at)`. Antes de cada condición recargo 1 M
filas.

**Primer resultado: los índices no importaron.** Con 0, 1 y 3 índices el
techo fue el mismo, ~2.500–2.700 escrituras/s, con Postgres en solo 0,4–0,6
de CPU. Las sesiones esperaban en `LWLock:WALWrite` detrás de un
`IO:WalSync`: cada commit espera el fsync del WAL, y como mucho 10 commits (el
pool) comparten cada uno. **El techo lo puso el disco.** El costo de los
índices quedaba escondido detrás.

Para verlo, repetí con `PG_SYNC_COMMIT=off`: el commit vuelve sin esperar el
fsync. Esto se puede perder en un crash; en la vida real es una decisión que
se toma por transacción, no para toda la base.

| `synchronous_commit=off` | 0 índices | 1 índice | 3 índices |
|---|---|---|---|
| WAL por INSERT | 198 B | 606 B | 744 B |
| CPU de Postgres a 8.000 req/s | 0,48 | 0,51 | 0,63 |
| POST mediano a 8.000 req/s | 0,44 ms | 0,99 ms | 0,98 ms |
| **techo** (a 14.000 req/s) | 13.580 req/s (el del stack, E1) | — | **11.400 req/s (−16 %)** |
| POST mediano a 14.000 req/s | 9 ms | — | 194 ms |

1. **Cada índice es otra estructura que actualizar en cada INSERT**
   (hipótesis 3): más WAL (×3 con el primero), más CPU y más latencia. Con 3
   índices el techo bajó un 16 %. Sin índices, el techo no lo ponía Postgres
   sino el resto del stack.
2. **Pero con commits durables el disco tapa todo.** En esta máquina, el
   costo de un índice solo aparece cuando el fsync deja de ser el cuello.

### Trampas de medición

- **El readiness atado a la base mezcla fallas.** Sin `READY_CHECK_DB=false`,
  las consultas lentas terminan en 503 de HAProxy, y parecen errores de la
  consulta.
- **Un experimento de construcción de índices necesita una carga que no
  dependa del índice.** La primera versión de E5b tenía 10 % de lecturas sin
  índice, que ya saturaban la CPU (p95 de 4 s en el control sin construir
  nada), y los p95 medían eso.
- **`ALTER SYSTEM SET synchronous_commit` no hizo nada.** El primario recibe
  `-c synchronous_commit=...` en la línea de comando (`PG_SYNC_COMMIT`), y la
  línea de comando le gana a `postgresql.auto.conf`. `show synchronous_commit`
  lo deja ver.
- **k6 solo desglosa por tag las métricas que tienen un threshold:** el
  script tiene uno para lecturas y otro para escrituras por eso.
- **Las escrituras de cada corrida agrandan la tabla:** recargo el seed antes
  de cada condición que compara techos.

**Conclusión.** Un índice cambia el orden de magnitud: de 15 a 9.400 req/s con
1 M filas, y de 1 a 6.950 con 10 M, porque el costo deja de depender del
tamaño de la tabla. Crearlo con la base en uso es el momento peligroso: el
`CREATE INDEX` común frenó todas las escrituras 20 s con 10 M filas, y por el
pool de PgBouncer arrastró también a las demás consultas. `CONCURRENTLY`
hizo lo mismo sin frenar a nadie. Cada índice encarece las escrituras (−16 %
de techo con 3), pero en esta máquina ese costo queda escondido detrás del
fsync del WAL mientras los commits sean durables.
