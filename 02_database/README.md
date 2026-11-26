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
- `REPLICA_CPUS` (1): CPU de cada réplica.
- `WRITE_RATIO` (0.1, en `make load`): proporción de escrituras de k6.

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
