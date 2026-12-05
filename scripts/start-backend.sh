#!/usr/bin/env bash
set +x
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
config=backend/.env.compose
port=${BACKEND_PORT:-8080}
if [[ ! $port =~ ^[1-9][0-9]{0,4}$ ]] || (( port > 65535 )); then
  echo 'Укажите корректный BACKEND_PORT.' >&2
  exit 1
fi

if [[ ! -e $config ]]; then
  if [[ ! -t 0 ]]; then
    printf '%s\n' 'Запустите скрипт в терминале для первого ввода настроек Supabase.' >&2
    exit 1
  fi
  printf 'URL проекта Supabase: ' >&2
  IFS= read -r supabase_url
  printf 'Ключ Supabase publishable: ' >&2
  IFS= read -rs supabase_key
  printf '\nАдрес фронта [http://127.0.0.1:5173]: ' >&2
  IFS= read -r auth_origin
  auth_origin=${auth_origin:-http://127.0.0.1:5173}
  if [[ ! $supabase_url =~ ^https://[a-zA-Z0-9.-]+/?$ ||
        ! $supabase_key =~ ^sb_publishable_[a-zA-Z0-9_-]+$ ||
        ! $auth_origin =~ ^http://(localhost|127\.0\.0\.1)(:[1-9][0-9]{0,4})?$ ]]; then
    echo 'Нужны HTTPS URL Supabase, ключ sb_publishable_ и локальный адрес фронта.' >&2
    exit 1
  fi
  if [[ $auth_origin =~ :([0-9]+)$ ]] && (( BASH_REMATCH[1] > 65535 )); then
    echo 'Порт фронта не должен превышать 65535.' >&2
    exit 1
  fi
  auth_origin=${auth_origin%:80}

  cursor_key=$(openssl rand -hex 32)
  umask 077
  temp_config=$(mktemp backend/.env.compose.XXXXXX)
  trap 'rm -f -- "$temp_config"' EXIT
  printf '%s\n' \
    "SUPABASE_URL=$supabase_url" \
    "SUPABASE_KEY=$supabase_key" \
    "AGENT_CURSOR_KEY=$cursor_key" \
    "AUTH_ORIGIN=$auth_origin" \
    'AUTH_ALLOW_INSECURE_HTTP=true' > "$temp_config"
  ln -- "$temp_config" "$config"
  rm -f -- "$temp_config"
  trap - EXIT
  unset supabase_key cursor_key
fi

BACKEND_PORT=$port docker compose up --build -d
for ((attempt=0; attempt<30; attempt++)); do
  if curl --silent --fail --max-time 2 --output /dev/null "http://127.0.0.1:$port/health/ready"; then
    status=$(curl --silent --max-time 2 --output /dev/null --write-out '%{http_code}' \
      "http://127.0.0.1:$port/api/v1/auth/session") || status=000
    if [[ $status == 401 ]]; then
      printf 'Go API готов на http://127.0.0.1:%s. Маршрут Auth отвечает.\n' "$port"
      exit 0
    fi
    printf 'API запущен, проверка Auth вернула HTTP %s. Проверьте %s.\n' "$status" "$config" >&2
    exit 1
  fi
  sleep 1
done

printf '%s\n' 'API не стал готов. Проверьте docker compose ps -a и docker compose logs migrate api.' >&2
exit 1
