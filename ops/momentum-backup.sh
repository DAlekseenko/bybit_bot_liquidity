#!/bin/sh
# Создаёт одну проверенную локальную копию действующей схемы momentum.
set -eu
umask 077

if [ "$#" -ne 1 ]; then
    echo 'Использование: momentum-backup.sh ПУТЬ_НОВОЙ_КОПИИ' >&2
    exit 2
fi
case "$1" in ''|-|*/|.|..|*/.|*/..) echo 'Нужно имя нового файла копии' >&2; exit 2 ;; esac
case "$1" in /*) target=$1 ;; *) target=$PWD/$1 ;; esac
parent=${target%/*}
parent=${parent:-/}
name=${target##*/}
if [ -e "$target" ] || [ -L "$target" ]; then
    echo 'Путь копии уже занят' >&2
    exit 1
fi

ops=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
stage=$(mktemp -d "$parent/.momentum-backup.XXXXXXXX")
trap 'rm -f "$stage/$name"; rmdir "$stage"' EXIT
trap 'exit 1' HUP INT TERM

# Обе утилиты из одного образа. Путь к сокету и параметры базы задаёт Compose.
postgres() {
    docker compose -f "$ops/docker-compose.momentum.yml" --env-file "$ops/momentum.env" exec -T postgres "$@"
}

postgres sh -ec 'exec pg_dump --host=/var/run/postgresql --username="$POSTGRES_USER" --dbname="$POSTGRES_DB" --no-password --format=custom --schema=momentum --no-owner --no-privileges' > "$stage/$name"
# Полное чтение распаковывает блоки данных и обнаруживает обрыв после оглавления.
postgres pg_restore --file=/dev/null --no-owner --no-privileges < "$stage/$name"
# ln добавляет исходное имя в каталог атомарно и отказывает при любом конфликте.
ln "$stage/$name" "$parent/"
