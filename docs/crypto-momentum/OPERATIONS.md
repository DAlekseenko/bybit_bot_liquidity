# Эксплуатация Crypto Momentum

Документ описывает локальный запуск Momentum в Docker Compose. Реальные деньги
не затрагиваются: Compose не передаёт контейнеру ключей Bybit и не включает
Mainnet. Исполнение на Testnet подключается отдельно (CM-054).

## Docker Compose (CM-057)

Состав — отдельный opt-in проект `momentum`, legacy `docker-compose.yml`, его
volumes и данные не используются:

| Файл | Назначение |
| --- | --- |
| `Dockerfile.momentum` | Сборка `cmd/momentum`; базовые образы закреплены по digest, итоговый образ distroless nonroot (UID 65532) |
| `Dockerfile.momentum.dockerignore` | В контекст сборки попадают только `go.mod`, `go.sum`, `cmd/`, `internal/`, `configs/`; `data/`, `dist/` и `.env` исключены |
| `ops/docker-compose.momentum.yml` | Сервисы `postgres`, публичный сбор `momentum` и виртуальный цикл `paper` |
| `ops/momentum.env.example` | Пример env; рабочий `ops/momentum.env` в Git не попадает |

Свойства:

- PostgreSQL 17 с данными в именованном volume `momentum_momentum-pgdata`; порты
  наружу не публикуются, база слушает только `127.0.0.1`. `momentum` делит с ней
  сетевой namespace (`network_mode: service:postgres`), потому что storage
  принимает только loopback DSN.
- `momentum` ждёт healthcheck базы, сам применяет миграции и выполняет
  `collect-once` по `configs/momentum.paper.yaml`: только публичные данные Bybit
  Testnet, без торговых вызовов. Контейнер read-only, `cap_drop: ALL`,
  `no-new-privileges`, без перезапуска.
- Ключей Bybit в Compose нет, поэтому отправка заявок невозможна.

### Запуск

```bash
cp ops/momentum.env.example ops/momentum.env   # задать MOMENTUM_POSTGRES_PASSWORD
docker compose -f ops/docker-compose.momentum.yml --env-file ops/momentum.env up --build momentum
```

Успешный сбор печатает одну JSON-строку с `batch_hash` и `cutoff_utc`. Каждый
запуск сохраняет batch под его hash; тот же batch повторно не записывается, а
изменившиеся публичные данные дают новый batch. Пароль — только `[A-Za-z0-9._-]`: он
подставляется в DSN без экранирования.

### Остановка и данные

```bash
docker compose -f ops/docker-compose.momentum.yml --env-file ops/momentum.env down      # данные сохраняются
```

`down -v` удаляет volume базы безвозвратно — только для одноразовых проверок.
Для smoke используйте отдельное имя проекта (`-p momentum-smoke`), чтобы не
задеть рабочий volume. Копирование и проверка восстановления описаны в [RECOVERY.md](RECOVERY.md).

### Обновление образов

Digest базовых образов меняется отдельным PR: обновить `FROM` и образ
`postgres`, собрать образ и повторить smoke. Мажорная версия PostgreSQL на
существующем volume не обновляется без резервной копии и плана миграции.

## Недельный Paper-цикл в Compose

Укажите в `ops/momentum.env` виртуальный счёт `MOMENTUM_PAPER_ACCOUNT`
с префиксом `paper/` и абсолютный путь `MOMENTUM_PAPER_INPUT_DIR` к каталогу
с файлами `config.yaml` и `profile.json`. Каталог контейнер читает под UID 65532.
Для недельного цикла в конфигурации нужны `mode: paper` и `start_policy: next_monday`.
Канонический `profile.json` содержит параметры симуляции и расписание funding.
В `model_id` конфигурации укажите SHA-256 канонической модели.

```sh
docker compose -f ops/docker-compose.momentum.yml --env-file ops/momentum.env --profile paper up -d --build paper
docker compose -f ops/docker-compose.momentum.yml --env-file ops/momentum.env --profile paper exec paper /usr/local/bin/momentum paper status -config /run/momentum-paper/config.yaml -account paper/demo
```

В команде статуса замените `paper/demo` выбранным счётом. Paper сам применяет
миграции, регистрирует владельца и использует публичные рыночные данные для
виртуальных исполнений. После остановки и повторного запуска с тем же проектом
Compose, счётом и входными файлами Paper продолжит работу с сохранённого тома.

## Локальные команды оператора paper

Для существующего paper-журнала задайте в окружении `MOMENTUM_POSTGRES_DSN` и
используйте конфигурацию и счёт запущенного paper-процесса. Команда статуса
только читает PostgreSQL. Миграции и первоначальная инициализация выполняются
отдельно. Одноразовые команды работают без обращения к бирже.

```sh
momentum paper status -config configs/momentum.paper.yaml -account paper/demo
```

В JSON поле `Control.State` содержит текущий режим и ревизию. `Actual` берётся
из подтверждённого префикса исполнений либо последнего завершённого цикла.
При отсутствии финансовой истории значение равно `null`. Денежные величины и
количества представлены точными дробями с полями `numerator` и `denominator`.
`Head`, `ReceiptHash` и `DataHash` идентифицируют вход, последний итог и
финансовую историю. `RegisteredSessionID` показывает регистрацию в журнале.
Для проверки живого владельца используется блокировка PostgreSQL.

Для `pause`, `resume` и `close-all` обязательны `-id`, `-actor`, `-reason`,
`-revision` и `-confirm`. Подставьте ревизию из свежего статуса.
`-actor` указывает локальную аудиторскую идентичность. Одно подтверждение
`pause` запрещает новые входы и сохраняет защитные операции и сверку.
Пример при текущей ревизии 1:

```sh
momentum paper pause -config configs/momentum.paper.yaml -account paper/demo -id pause-001 -actor operator/local -reason "Проверка данных" -revision 1 -confirm
```

При потере ответа повторите ту же команду со всеми исходными параметрами.
`History.Applied` содержит первоначальный результат, `History.Current` —
актуальную запись на момент чтения. Изменение параметров под тем же ID даёт
конфликт. При `APPLIED_CURRENT_UNAVAILABLE` исходный аудит подтверждён, CLI
завершается с ошибкой. Проверьте журнал перед следующей командой.

Принятый `close-all` возвращает `APPLIED`. Запущенный или восстановленный
paper-процесс исполняет виртуальное закрытие. Проверяйте `status`: при
`Close.State=PENDING` работа ожидает завершения, при `BLOCKED` проверьте
позиции в `Actual` и сохранённый итог. `CLOSED` подтверждает совпадающий
`COMPLETED` receipt и нулевые остатки. `resume` требует свободного владельца
и свежей сверки. При занятом владельце дождитесь освобождения. При открытом
входе закрытия дождитесь завершения работы paper-процесса и прочитайте статус
перед повтором.

## Локальная диагностика

`momentum health` читает PostgreSQL по `MOMENTUM_POSTGRES_DSN` в одной
read-only транзакции. Укажите конфигурацию Paper или Testnet, счёт и
Testnet-датасет, в который импортируются часовые mark. Для Testnet счёт
должен совпасть с конфигурацией. Пороги в примере относятся только к отчёту.

```sh
momentum health -config configs/momentum.paper.yaml -account paper/demo \
  -dataset local-market -heartbeat-age 2m -mark-age 2h
```

JSON содержит время UTC, проверенную версию схемы, последнюю ревизию
управления и совпадение её конфигурации. `open_session_heartbeat` отражает
последнюю запись незавершённой сессии. `hourly_marks` измеряет возраст
от закрытия последнего подтверждённого часа для каждого символа.
Неподтверждённые и будущие записи показаны отдельно. Возраст на границе порога
считается свежим. Успешный вызов означает, что удалось прочесть снимок.
Допуск к отправке проверяет исполнитель отдельно. Ошибка схемы или подключения
завершает команду с ненулевым кодом.

## Проверка сохранённого плана Testnet

`momentum testnet preflight -config FILE -run ID -plan-hash HEX` читает
существующий локальный журнал и сверяет UID выделенного счёта до запросов
баланса, позиций и правил инструментов. Для разрешённой оператором ручной
проверки нужны `MOMENTUM_POSTGRES_DSN`, `MOMENTUM_TESTNET_ACCOUNT_UID`,
`MOMENTUM_TESTNET_API_KEY` и `MOMENTUM_TESTNET_API_SECRET` из окружения.
Команда работает при выключенном `trading_enabled`. Ответ `checks_passed`
подтверждает проверки конкретной ревизии в момент чтения. Результат `blocked`
содержит причины. При разных временах баланса и плана результат `partial`
показывает, что equity несопоставима. Оба состояния возвращают ненулевой код. Полная сверка истории,
владение процессом и подтверждение оператора обязательны отдельно для отправки.

### Подготовка первого недельного плана Testnet

Команда `collect-once` с выбранной конфигурацией Testnet сохраняет подтверждённые дневные свечи и сигналы ROC30 в локальную PostgreSQL. Для планового понедельника передайте возвращённый `batch_hash`, точную согласованную одностороннюю комиссию и окно подготовки. Пример использует значения окружения, которые оператор заполняет для конкретного окна.

```sh
momentum testnet prepare -config "$CONFIG" -signals "$BATCH_HASH" -scheduled "$MONDAY_UTC" -fee-rate "$FEE_RATE" -window "$PREPARE_WINDOW" -timeout "$TIMEOUT"
```

Для чтения счёта используются `MOMENTUM_TESTNET_ACCOUNT_UID`, `MOMENTUM_TESTNET_API_KEY` и `MOMENTUM_TESTNET_API_SECRET`. Для сохраняемого плана выберите конфигурацию, которая будет предъявлена при исполнении. Значение `trading_enabled` входит в её хэш. Выключенный пример подходит для публичного сбора; подготовка с ним завершится до резервирования недели. Сама команда `prepare` умеет только читать биржу, отдельное разрешение на отправку проверяет `run`. Сохраните первый ответ с хэшами плана, конфигурации и источника, временем оценки equity, комиссией и целевыми количествами. Повторная команда возвращает уже сохранённый план этого слота с `existing: true`. Сведения о комиссии и пакете, переданные при повторе, не приписываются исходному плану. Для исполнения отдельно проверяются исходный счёт, история, состояние управления и разрешение на точный plan hash.
