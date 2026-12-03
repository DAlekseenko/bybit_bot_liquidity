# Проверка резервной копии Momentum

При работающем PostgreSQL из проекта `ops/docker-compose.momentum.yml` укажите
новое имя файла в приватном локальном каталоге. Рабочий `ops/momentum.env`
читает Docker Compose. Сервис приложения для копирования не требуется.

```sh
mkdir -m 700 ./momentum-backups
ops/momentum-backup.sh ./momentum-backups/momentum-01.dump
```

Копия содержит схему `momentum` с таблицами, данными, последовательностями,
индексами, функциями и ограничениями на одном снимке PostgreSQL. Скрипт читает
архив целиком перед публикацией. Файл получает режим 0600, а готовая копия
под существующим именем сохраняется. Архив содержит историю счёта. Храните
его в закрытом каталоге и сверяйте сохранённую отдельно SHA-256 при переносе.

## Пробное восстановление

Используйте **отдельный временный экземпляр PostgreSQL 17** без подключения
Momentum. Команды выполняются в этом экземпляре под его локальным владельцем.
Задайте `archive` путём к переданной копии и проверьте имя сервера и базы.
`createdb` должен успешно создать новую пустую базу из `template0`.
При существующем имени выберите другое и повторите с начала.

```sh
pg_restore --list "$archive"
createdb --template=template0 momentum_restore_check &&
  pg_restore --exit-on-error --single-transaction --no-owner --no-privileges \
    --dbname=momentum_restore_check "$archive"
```

Сопоставьте результаты с зафиксированными на момент копирования значениями.
Проверяйте конкретные строки для нужного счёта, запуска и датасета. Например,
в `psql` укажите значения переменных `env`, `account`, `strategy`, `link`,
`dataset`, `symbol` и выполните запросы в восстановленной базе.

```sql
SELECT revision, mode, action, reason FROM momentum.control_revisions
 WHERE environment=:'env' AND account_id=:'account' AND strategy_id=:'strategy'
 ORDER BY revision DESC LIMIT 1;
SELECT intent_id, run_id, plan_revision, state, quantity FROM momentum.order_intents
 WHERE environment=:'env' AND account_id=:'account' AND order_link_id=:'link';
SELECT execution_id, quantity, execution_price, fee_usdt FROM momentum.fills
 WHERE environment=:'env' AND account_id=:'account' AND order_link_id=:'link';
SELECT e.kind, e.source_id, e.amount_usdt FROM momentum.ledger_entries e
 JOIN momentum.fills f USING (environment,account_id,execution_id)
 WHERE f.environment=:'env' AND f.account_id=:'account' AND f.order_link_id=:'link'
 ORDER BY e.source_id, e.kind;
SELECT interval_code, lower_open, upper_open, revision, next_end, state
 FROM momentum.candle_import_progress WHERE environment=:'env' AND dataset_id=:'dataset'
 AND symbol=:'symbol' ORDER BY interval_code, lower_open;
```

При потере базы остановите исполнение. Сохраните исходную копию, результат
восстановления и расхождения. Между моментом копии и остановкой могли пройти
заявки и исполнения. Вплоть до сверки с подтверждённой историей биржи и
контрольной ревизией счёта запуск исполнения остаётся заблокированным.
Состояние HALTED требует штатного подтверждённого возобновления оператором.
