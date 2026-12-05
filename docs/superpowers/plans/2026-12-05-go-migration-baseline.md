# Базовый замер перед переходом на Go (Task 0)

Снято на Unraid командами только на чтение (`docker stats --no-stream`, `docker image ls`, `docker inspect`, чтение `/proc` внутри контейнера `InternetHealth`). Контейнер не менялся. Замер один, в покое; во время speedtest не снимался.

| Показатель | Значение |
|---|---|
| Версия по `/api/about` | 1.5.2-dev |
| `docker stats`, память контейнера | 87,96 МиБ |
| CPU в покое | 0,03 % |
| gunicorn master (PID 1), RSS / пик | 23,8 МБ / 28,9 МБ |
| gunicorn worker (приложение), RSS | 69,1 МБ |
| Сумма RSS процессов | ≈ 93 МБ |
| Размер образа | 142 МБ |
| Сеть | bridge, `CapAdd` пусто, не privileged, sysctl не заданы |
| Пользователь процесса | uid 99, gid 100 |
| Capabilities (`CapEff`/`CapPrm`/`CapAmb`) | все 0 |
| `net.ipv4.ping_group_range` | `0 2147483647` |

## Выводы для плана

- Пинг под uid 99 работает **без capabilities**: gid 100 входит в `ping_group_range`, значит хватает неprivileged ICMP-сокета. `CAP_NET_RAW` в этой конфигурации не нужен и не выдаётся; raw-сокет остаётся только запасным вариантом для хостов с другим `ping_group_range`.
- Целевые значения для проверки (Global Constraints): RSS в покое ≤ 46 МБ (50 % от ≈ 93 МБ; по `docker stats` ≤ 44 МиБ), образ ≤ 25 МБ.
- Версия 1.5.2-dev на сервере, а не 1.5.1: надо выяснить, откуда взялся такой образ (тег `latest` собран из `main`?), прежде чем сравнивать с релизом 1.5.1.
