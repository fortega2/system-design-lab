# Fase 2 · Base de datos

El stack de la fase 1 (HAProxy y réplicas de la app) con la base como
protagonista: primero un pooler de conexiones (PgBouncer) entre la app y
Postgres, después réplicas de lectura y por último failover automático. La
pregunta de fondo: qué se puede escalar de una base relacional y qué cuesta
cada pieza que se agrega.

![Arquitectura de la fase 2](diagrams/architecture.svg)

Líneas sólidas: el camino de una query. Punteadas: observabilidad. Las réplicas
de lectura y el pool de lectura de la app (`DATABASE_READ_URL`) todavía no
existen: el diagrama muestra hacia dónde va la fase. Fuente en
[`diagrams/architecture.d2`](diagrams/architecture.d2) (`make diagrams`).

## Cómo correrla

```bash
make up PHASE=02_database                                # directo a Postgres (línea de base)
make up PHASE=02_database DB_VIA=pgbouncer               # la app pasa por PgBouncer
make load PHASE=02_database RATE=18000 DURATION=2m
make down PHASE=02_database
```

Perillas propias: `DB_VIA` (`postgres` | `pgbouncer`: el host al que apunta
`DATABASE_URL`) y `PGB_POOL_SIZE` (10: conexiones reales de PgBouncer a
Postgres). Hereda todas las de la fase 1 (`APP_REPLICAS`, `LB_ALGO`,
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

La fase tiene su propio volumen de Postgres: la primera vez arranca con la base
vacía.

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
