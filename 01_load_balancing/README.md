# Fase 1 · Escalado horizontal y load balancing

Tres réplicas de la app detrás de HAProxy, compartiendo el Postgres de la fase 0.
La pregunta de fondo: qué gana el sistema al tener varias copias de la app, y
qué no gana mientras todas dependan de la misma base.

![Arquitectura de la fase 1](diagrams/architecture.svg)

Líneas sólidas: el camino de un request. Punteadas: observabilidad y health
checks. Fuente en [`diagrams/architecture.d2`](diagrams/architecture.d2)
(`make diagrams`).

## Cómo correrla

```bash
make up PHASE=01_load_balancing                          # observabilidad + Postgres + 3 réplicas + HAProxy
make load PHASE=01_load_balancing RATE=200 DURATION=5m   # k6 contra HAProxy (script de la fase 0)
make down PHASE=01_load_balancing
```

Perillas sin editar el compose: `APP_REPLICAS` (3), `LB_ALGO`
(`roundrobin` | `leastconn`), `SERVER_MAXCONN` (0, sin límite: requests
simultáneos por réplica, el resto espera en la cola de HAProxy), `LB_CPUS` (2),
y las de la fase 0 (`PG_CPUS`, `APP_CPUS`, `DB_MAX_CONNS`).

Scripts de carga (`LOAD_SCRIPT`): `constant.js` (default, el de la fase 0) y
`slow.js` (`/slow` bimodal: `SLOW_RATIO=0.1 FAST_MS=10 SLOW_MS=500`).
`BASE_URL=http://app:8080` le pega directo a la app sin pasar por HAProxy (con
`APP_REPLICAS=1`, para comparar). Para agregar réplicas con el stack levantado:
`docker compose -f 01_load_balancing/compose.yaml up -d --no-recreate --scale app=4 app`.

| Qué | Dónde |
|---|---|
| HAProxy (entrada de la app) | http://localhost:8080 (`X-Instance` dice qué réplica respondió) |
| Dashboard RED | http://localhost:3000/d/lab-overview |
| Prometheus | http://localhost:9090 |

La fase tiene su propio volumen de Postgres: la primera vez arranca con la base
vacía.

## Cómo descubre HAProxy las réplicas

`server-template app 6 app:8080` crea seis slots (`app1`…`app6`) y los llena con
las IPs que devuelve el DNS de Docker para `app`. Los slots sin IP quedan en
MAINT. Dos consecuencias que se vieron al armarla:

- **Los nombres no coinciden.** El slot `app3` de HAProxy puede ser el container
  `app-2`: el orden lo pone la respuesta DNS, no compose.
- **Una réplica parada sale por DNS, no por health check.** Al hacer
  `docker kill` de una réplica, Docker la borra del DNS y HAProxy la pasa a MAINT
  ("No IP for server") sin esperar a que fallen los checks. El health check
  (`inter 2s fall 3`) solo decide cuando el proceso sigue en el DNS pero no
  responde bien, por ejemplo con `docker pause`.

## Experimentos

Pendientes: round robin vs least connections, matar una réplica bajo carga,
`/readyz` con y sin la base, estado en memoria y sticky sessions, deploy
gradual, y las preguntas abiertas de la fase 0.
