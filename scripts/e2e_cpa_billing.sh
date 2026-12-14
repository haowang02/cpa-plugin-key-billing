#!/usr/bin/env bash

set -euo pipefail

# Usage: e2e_cpa_billing.sh [目标 ...]
#
# Each argument names one CLIProxyAPI to test, and they are tested in turn:
#
#	不传参数            GitHub 上的最新发布版
#	8.0.44              GitHub 上的该发布版
#	../CLIProxyAPI      代码目录，现场构建
#	../cli-proxy-api    可执行文件，直接使用
# Set CPA_E2E_REQUIRE_TOKEN_DETAILS=1 for hosts that expose image, audio, and
# cache-TTL counters. Each added streaming/nonstreaming case must then report all details.
readonly github_repo="router-for-me/CLIProxyAPI"
# The upstream is scripts/dummy_provider.py: it answers all four protocols and
# Images API requests, so model requests use dummy credentials and fixed token
# counts. Reference prices are downloaded separately from models.dev.
readonly upstream_api_key="dummy-upstream-key-e2e"
readonly expected_input_tokens=128
readonly expected_output_tokens=8
readonly expected_cache_read_tokens=32
readonly expected_cache_write_tokens=16
readonly usage_settle_seconds=1
readonly base_port="${CPA_E2E_BASE_PORT:-28317}"
readonly require_token_details="${CPA_E2E_REQUIRE_TOKEN_DETAILS:-0}"
case "$require_token_details" in
  0|1) ;;
  *) echo "CPA_E2E_REQUIRE_TOKEN_DETAILS 必须为 0 或 1。" >&2; exit 1 ;;
esac
targets=("$@")
if (( ${#targets[@]} == 0 )); then
  targets=(latest)
fi

for command_name in curl jq tar go python3; do
  if ! command -v "$command_name" >/dev/null 2>&1; then
    echo "缺少命令：$command_name" >&2
    exit 1
  fi
done

case "$(uname -s)" in
  Darwin) platform="darwin"; plugin_extension="dylib" ;;
  Linux) platform="linux"; plugin_extension="so" ;;
  *) echo "仅支持 macOS 和 Linux。" >&2; exit 1 ;;
esac

case "$(uname -m)" in
  arm64|aarch64) architecture="aarch64" ;;
  x86_64|amd64) architecture="amd64" ;;
  *) echo "不支持当前处理器架构：$(uname -m)" >&2; exit 1 ;;
esac

script_dir="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
repo_dir="$(CDPATH= cd -- "$script_dir/.." && pwd)"
cache_dir="${CPA_E2E_CACHE_DIR:-${TMPDIR:-/tmp}/cpa-key-billing-e2e-cache}"
run_dir="$(mktemp -d "${TMPDIR:-/tmp}/cpa-key-billing-e2e.XXXXXX")"
active_pid=""
upstream_pid=""
upstream_port=""

cleanup() {
  local status=$?
  trap - EXIT INT TERM
  if [[ -n "$active_pid" ]]; then
    kill "$active_pid" >/dev/null 2>&1 || true
    wait "$active_pid" >/dev/null 2>&1 || true
  fi
  if [[ -n "$upstream_pid" ]]; then
    kill "$upstream_pid" >/dev/null 2>&1 || true
    wait "$upstream_pid" >/dev/null 2>&1 || true
  fi
  find "$run_dir" -type f -name config.yaml -delete 2>/dev/null || true
  if [[ "${CPA_E2E_KEEP:-0}" == "1" ]]; then
    echo "测试文件保留在：$run_dir"
  else
    rm -rf "$run_dir"
  fi
  exit "$status"
}
trap cleanup EXIT INT TERM

log_stage() {
  printf '\n==> %s\n' "$*"
}

log_step() {
  printf '  - %s\n' "$*"
}

log_ok() {
  printf '  ✓ %s\n' "$*"
}

mkdir -p "$cache_dir" "$run_dir/plugin"
plugin_path="$run_dir/plugin/cpa-key-billing.$plugin_extension"
log_stage "构建计费插件"
(
  cd "$repo_dir"
  GOCACHE="$cache_dir/go-build" CGO_ENABLED=1 \
    go build -buildvcs=false -tags cshared -buildmode=c-shared \
    -o "$plugin_path" ./cmd/cpa-key-billing
)
rm -f "$run_dir/plugin/cpa-key-billing.h"

github_json() {
  curl -fsSL \
    -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" \
    -H "User-Agent: cpa-key-billing-e2e" \
    "$1"
}

latest_version=""
resolve_version() {
  local version="$1"
  if [[ "$version" != "latest" ]]; then
    printf '%s' "${version#v}"
    return
  fi
  if [[ -z "$latest_version" ]]; then
    latest_version="$(github_json "https://api.github.com/repos/$github_repo/releases/latest" | jq -er '.tag_name | ltrimstr("v")')"
  fi
  printf '%s' "$latest_version"
}

checksum_file() {
  local file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  else
    shasum -a 256 "$file" | awk '{print $1}'
  fi
}

download_host() {
  local version="$1"
  local asset="CLIProxyAPI_${version}_${platform}_${architecture}.tar.gz"
  local archive="$cache_dir/$asset"
  local checksums="$cache_dir/checksums-$version.txt"
  local release_url="https://github.com/$github_repo/releases/download/v$version"
  local expected actual

  if [[ ! -s "$archive" ]]; then
    log_step "下载 CLIProxyAPI v${version}" >&2
    curl -fL --retry 3 --output "$archive.part" "$release_url/$asset"
    mv "$archive.part" "$archive"
  fi
  if [[ ! -s "$checksums" ]]; then
    curl -fsSL --retry 3 --output "$checksums.part" "$release_url/checksums.txt"
    mv "$checksums.part" "$checksums"
  fi
  expected="$(awk -v name="$asset" '$2 == name || $2 == "*" name {print $1; exit}' "$checksums")"
  actual="$(checksum_file "$archive")"
  if [[ -z "$expected" || "$actual" != "$expected" ]]; then
    echo "CLIProxyAPI v$version 校验和不匹配。" >&2
    exit 1
  fi
  printf '%s' "$archive"
}

# resolve_host prepares one target and reports what it is through host_label and
# host_binary. Anything that is not a directory or an executable is read as a
# release version, "latest" included.
host_label=""
host_binary=""
resolve_host() {
  local target="$1"
  local host_dir="$2"
  local version archive

  if [[ -d "$target" ]]; then
    host_label="${target}（源码构建）"
    host_binary="$host_dir/cli-proxy-api"
    log_step "从源码构建 CLIProxyAPI：${target}"
    (
      cd "$target"
      GOCACHE="$cache_dir/go-build" go build -o "$host_binary" ./cmd/server
    )
    return
  fi
  if [[ -f "$target" && -x "$target" ]]; then
    host_label="$target"
    host_binary="$(CDPATH= cd -- "$(dirname -- "$target")" && pwd)/$(basename -- "$target")"
    return
  fi
  version="$(resolve_version "$target")"
  archive="$(download_host "$version")"
  tar -xzf "$archive" -C "$host_dir"
  host_label="v$version"
  host_binary="$(find "$host_dir" -type f -name 'cli-proxy-api' -perm -111 | head -n 1)"
}

# The dummy upstream binds an ephemeral port and reports it on its first line
# of output, so concurrent runs of this suite never contend for one.
start_upstream() {
  local log_file="$run_dir/upstream.log"
  local attempts=0
  python3 "$script_dir/dummy_provider.py" --port 0 >"$log_file" 2>&1 &
  upstream_pid=$!
  while (( attempts < 100 )); do
    upstream_port="$(sed -n 's|^dummy provider: http://127.0.0.1:||p' "$log_file" | head -n 1)"
    if [[ -n "$upstream_port" ]] &&
      curl -fsS --max-time 1 "http://127.0.0.1:$upstream_port/health" >/dev/null 2>&1; then
      return
    fi
    if ! kill -0 "$upstream_pid" >/dev/null 2>&1; then
      echo "dummy provider 启动失败：" >&2
      cat "$log_file" >&2 || true
      return 1
    fi
    attempts=$((attempts + 1))
    sleep 0.1
  done
  echo "等待 dummy provider 启动超时。" >&2
  return 1
}

wait_for_server() {
  local port="$1"
  local attempts=0
  while (( attempts < 120 )); do
    if ! kill -0 "$active_pid" >/dev/null 2>&1; then
      echo "CLIProxyAPI 启动失败。" >&2
      return 1
    fi
    if curl -fsS --max-time 1 "http://127.0.0.1:$port/healthz" >/dev/null 2>&1; then
      sleep 0.1
      if kill -0 "$active_pid" >/dev/null 2>&1; then
        return
      fi
    fi
    attempts=$((attempts + 1))
    sleep 0.5
  done
  echo "等待 CLIProxyAPI 启动超时。" >&2
  return 1
}

port_available() {
  python3 -c 'import socket, sys
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
try:
    s.bind(("127.0.0.1", int(sys.argv[1])))
except OSError:
    raise SystemExit(1)
finally:
    s.close()' "$1"
}

management_call() {
  local method="$1"
  local port="$2"
  local path="$3"
  shift 3
  curl -fsS --max-time 30 \
    -X "$method" \
    -H "Authorization: Bearer e2e-management-key" \
    "$@" \
    "http://127.0.0.1:$port$path"
}

account_call() {
  local port="$1"
  local path="$2"
  curl -fsS --max-time 30 \
    -H "Authorization: Bearer e2e-downstream-key" \
    "http://127.0.0.1:$port$path"
}

protocol_label() {
  case "$1" in
    chat) printf 'OpenAI Chat' ;;
    responses) printf 'OpenAI Responses' ;;
    anthropic) printf 'Anthropic Messages' ;;
    gemini) printf 'Gemini' ;;
  esac
}

# Client headers the plugin records with each request's origin.
e2e_user_agent="cpa-key-billing-e2e/1.0"
e2e_forwarded_for="192.0.2.10, 198.51.100.20"

# Each client API authenticates the downstream key its own way.
client_headers() {
  printf '%s\n' "Content-Type: application/json" "User-Agent: $e2e_user_agent" "X-Forwarded-For: $e2e_forwarded_for"
  case "$1" in
    anthropic)
      printf '%s\n' "x-api-key: e2e-downstream-key" "anthropic-version: 2023-06-01"
      ;;
    gemini)
      printf '%s\n' "x-goog-api-key: e2e-downstream-key"
      ;;
    *)
      printf '%s\n' "Authorization: Bearer e2e-downstream-key"
      ;;
  esac
}

# The Gemini API names the model and the streaming mode in the path instead of
# the body, so an endpoint is only known once both are.
client_endpoint() {
  local client="$1"
  local requested_model="$2"
  local stream="$3"
  case "$client" in
    chat) printf '/v1/chat/completions' ;;
    responses) printf '/v1/responses' ;;
    images) printf '/v1/images/generations' ;;
    anthropic) printf '/v1/messages' ;;
    gemini)
      if [[ "$stream" == "true" ]]; then
        printf '/v1beta/models/%s:streamGenerateContent?alt=sse' "$requested_model"
      else
        printf '/v1beta/models/%s:generateContent' "$requested_model"
      fi
      ;;
  esac
}

api_call() {
  local port="$1"
  local name="$2"
  local path="$3"
  local body="$4"
  local client_format="$5"
  local output="$6"
  local -a headers
  local header_line http_status error_message

  headers=()
  while IFS= read -r header_line; do
    headers+=(-H "$header_line")
  done < <(client_headers "$client_format")
  if ! http_status="$(curl -sS -N --max-time 300 \
    "${headers[@]}" \
    --data "$body" \
    --output "$output" \
    --write-out '%{http_code}' \
    "http://127.0.0.1:$port$path")"; then
    echo "请求失败：$name" >&2
    return 1
  fi
  if [[ "$http_status" != 2* ]]; then
    error_message="$(jq -r '.error.message // .message // empty' "$output" 2>/dev/null || true)"
    echo "请求失败：${name}（HTTP ${http_status}${error_message:+，${error_message}}）" >&2
    return 1
  fi
  if jq -e '(.type? == "error") or (.error? != null)' "$output" >/dev/null 2>&1 ||
    grep -Eq '^data:.*"type"[[:space:]]*:[[:space:]]*"error"' "$output"; then
    echo "上游返回错误：$name" >&2
    return 1
  fi
}

# extract_downstream_usage reports the input and output tokens the client was
# told about, as [total input, total output]. A streaming answer is read down to
# the last usage object its events carried, which is the one that settles the
# turn — and the only one CLIProxyAPI itself bills from.
extract_downstream_usage() {
  local client_format="$1"
  local stream="$2"
  local response_file="$3"
  local usage

  if [[ "$stream" == "true" ]]; then
    usage="$(jq -Rs '
      [ split("\n")[] | sub("\r$"; "") | select(startswith("data:")) | sub("^data:[ ]?"; "") |
        select(. != "[DONE]") | fromjson? |
        (.usage? // .message.usage? // .response.usage? // .usageMetadata?) |
        select(type == "object") ] | last
    ' "$response_file")"
  else
    usage="$(jq '.usage // .usageMetadata' "$response_file")"
  fi

  case "$client_format" in
    chat) jq -er '[.prompt_tokens, .completion_tokens] | @tsv' <<<"$usage" ;;
    responses) jq -er '[.input_tokens, .output_tokens] | @tsv' <<<"$usage" ;;
    # Anthropic keeps the cached buckets beside input_tokens; the others count
    # them inside the prompt total. Reasoning is output wherever it is reported.
    anthropic)
      jq -er '[
        (.input_tokens + (.cache_read_input_tokens // 0) + (.cache_creation_input_tokens // 0)),
        .output_tokens
      ] | @tsv' <<<"$usage"
      ;;
    gemini)
      jq -er '[.promptTokenCount, (.candidatesTokenCount + (.thoughtsTokenCount // 0))] | @tsv' <<<"$usage"
      ;;
  esac
}

# Every request carries an output budget the way a real client does. The dummy
# upstream answers well under it, so nothing is ever truncated.
readonly max_output_tokens=128

request_body() {
  local client="$1"
  local requested_model="$2"
  local stream="$3"
  local prompt="$4"
  local program
  case "$client" in
    chat)
      program='{model: $model, messages: [{role: "user", content: $prompt}], max_tokens: $budget, stream: $stream} +
        (if $stream then {stream_options: {include_usage: true}} else {} end)'
      ;;
    responses)
      program='{
        model: $model,
        input: [{type: "message", role: "user", content: [{type: "input_text", text: $prompt}]}],
        max_output_tokens: $budget,
        stream: $stream
      }'
      ;;
    anthropic)
      program='{model: $model, messages: [{role: "user", content: $prompt}], max_tokens: $budget, stream: $stream}'
      ;;
    images)
      program='{model: $model, prompt: $prompt, size: "1024x1024", quality: "low", n: 1, stream: $stream}'
      ;;
    gemini)
      # The model and the streaming mode belong to the URL here, so the body
      # carries neither.
      program='{contents: [{role: "user", parts: [{text: $prompt}]}], generationConfig: {maxOutputTokens: $budget}}'
      ;;
  esac
  jq -nc --arg model "$requested_model" --arg prompt "$prompt" \
    --argjson stream "$stream" --argjson budget "$max_output_tokens" "$program"
}

provider_credential() {
  local provider
  case "$1" in
    chat) provider="dummy-chat-e2e" ;;
    responses) provider="codex" ;;
    anthropic) provider="claude" ;;
    gemini) provider="gemini" ;;
  esac
  printf '%s · %s…%s' "$provider" "${upstream_api_key:0:6}" "${upstream_api_key: -4}"
}

wait_for_event_count() {
  local port="$1"
  local expected_count="$2"
  local request_events_file="$3"
  local attempt=0 actual_count=0

  while (( attempt < 50 )); do
    if ! management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$request_events_file"; then
      echo "读取请求事件失败。" >&2
      return 1
    fi
    actual_count="$(jq -er '.entries | length' "$request_events_file")"
    if [[ "$actual_count" == "$expected_count" ]]; then
      return
    fi
    if (( actual_count > expected_count )); then
      break
    fi
    attempt=$((attempt + 1))
    sleep 0.1
  done
  echo "请求事件数量为 ${actual_count}，预期 ${expected_count}。" >&2
  return 1
}

assert_token_detail_billing() {
  local port="$1" runtime_dir="$2" expected_count="$3"
  local protocol model stream body response_file events_file endpoint details observed
  management_call DELETE "$port" "/v0/management/plugins/cpa-key-billing/prices?model_id=codex%2Fgpt-image-1.5" >/dev/null
  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/prices" \
    -H "Content-Type: application/json" \
    --data '{"model_id":"e2e-chat-audio","currency":"USD","input_per_1m":1,"cache_read_per_1m":0.1,"cache_write_per_1m":1.25,"output_per_1m":2,"audio_input_per_1m":5,"audio_cache_read_per_1m":2,"audio_output_per_1m":10}' >/dev/null
  for protocol in images anthropic chat; do
    case "$protocol" in
      images) model="codex/gpt-image-1.5" ;;
      anthropic) model="e2e-claude-cache-ttl" ;;
      chat) model="e2e-chat-audio" ;;
    esac
    for stream in false true; do
      body="$(request_body "$protocol" "$model" "$stream" "Draw a small blue square.")"
      response_file="$runtime_dir/responses/token-detail-$protocol-$stream.txt"
      events_file="$runtime_dir/responses/token-detail-$protocol-$stream.json"
      endpoint="$(client_endpoint "$protocol" "$model" "$stream")"
      api_call "$port" "Token 明细：$protocol ($stream)" "$endpoint" "$body" "$protocol" "$response_file"
      if [[ "$protocol" == images ]]; then
        if ! jq -eRs --argjson stream "$stream" '
          (if $stream then
             [split("\n")[] | select(startswith("data:")) | sub("^data:[ ]?"; "") | fromjson? |
               select(.type == "image_generation.completed")] | last
           else fromjson end) |
          (if $stream then .b64_json else .data[0].b64_json end | length > 0) and
          .usage.input_tokens == 80 and .usage.output_tokens == 1056
        ' "$response_file" >/dev/null; then
          echo "Images API 未返回预期图像及 usage：stream=$stream。" >&2
          return 1
        fi
      fi
      expected_count=$((expected_count + 1))
      wait_for_event_count "$port" "$expected_count" "$events_file"
      details="$(jq -c --arg protocol "$protocol" '.entries[0].cost |
        if $protocol == "images" then {image_input_tokens, image_cache_read_tokens, image_output_tokens}
        elif $protocol == "anthropic" then {cache_write_5m_tokens, cache_write_1h_tokens}
        else {audio_input_tokens, audio_cache_read_tokens, audio_output_tokens} end' "$events_file")"
      observed="$(jq -r 'if all(.[]; . != null) then "complete" elif any(.[]; . != null) then "partial" else "absent (parent-rate fallback)" end' <<<"$details")"
      log_step "Token 明细观测：$protocol stream=$stream strict=$require_token_details observed=$observed $details"
      if ! jq -e --arg model "$model" --arg protocol "$protocol" --arg endpoint "$endpoint" \
        --argjson stream "$stream" --argjson strict "$require_token_details" '
        def near($expected): (. - $expected | fabs) < 0.000000000001;
        .entries[0] | .billing_model == $model and .accounting_quality == "complete" and .failed == false and
        .endpoint == $endpoint and .stream == $stream and
        (if $protocol == "images" then
          .price_source == "builtin" and (.cost |
            (if $strict == 1 then .image_input_tokens != null and .image_cache_read_tokens != null and .image_output_tokens != null else true end) and
            .uncached_input_tokens == 80 and .cache_read_tokens == 0 and .cache_write_tokens == 0 and .billed_output_tokens == 1056 and
            (if .image_input_tokens != null then
              .image_input_tokens == 50 and .image_cache_read_tokens == 0 and
              .applied_image_input_per_1m == 8 and .applied_image_cache_read_per_1m == 2 and
              (.image_input | near(50 * 8 / 1000000)) and (.image_cache_read == 0) and
              (.uncached_input | near((30 * 5 + 50 * 8) / 1000000))
             else .image_cache_read_tokens == null and (.uncached_input | near(80 * 5 / 1000000)) end) and
            (if .image_output_tokens != null then
              .image_output_tokens == 1056 and .applied_image_output_per_1m == 32 and
              (.image_output | near(1056 * 32 / 1000000)) and (.output | near(1056 * 32 / 1000000))
             else (.output | near(1056 * 10 / 1000000)) end) and .cache_read == 0 and .cache_write == 0)
         elif $protocol == "anthropic" then
          .price_source == "custom" and (.cost |
            (if $strict == 1 then .cache_write_5m_tokens != null and .cache_write_1h_tokens != null else true end) and
            .uncached_input_tokens == 80 and .cache_read_tokens == 32 and .cache_write_tokens == 16 and .billed_output_tokens == 8 and
            (.cache_write_5m_tokens == null or .cache_write_5m_tokens == 6) and
            (.cache_write_1h_tokens == null or .cache_write_1h_tokens == 10) and
            (if .cache_write_1h_tokens != null then
              (.applied_cache_write_1h_per_1m | near(2)) and (.cache_write_1h | near(10 * 2 / 1000000)) and
              (.cache_write | near((6 * 1.25 + 10 * 2) / 1000000))
             else (.cache_write | near(16 * 1.25 / 1000000)) end) and
            (.uncached_input | near(80 / 1000000)) and (.cache_read | near(32 * 0.1 / 1000000)) and
            (.output | near(8 * 2 / 1000000)))
         else
          .price_source == "custom" and (.cost |
            .currency == "USD" and
            (if $strict == 1 then .audio_input_tokens != null and .audio_cache_read_tokens != null and .audio_output_tokens != null else true end) and
            .uncached_input_tokens == 80 and .cache_read_tokens == 32 and .cache_write_tokens == 16 and .billed_output_tokens == 8 and
            (if .audio_input_tokens != null then
              .audio_input_tokens == 20 and .audio_cache_read_tokens == 4 and
              .applied_audio_input_per_1m == 5 and .applied_audio_cache_read_per_1m == 2 and
              (.audio_input | near(20 * 5 / 1000000)) and (.audio_cache_read | near(4 * 2 / 1000000)) and
              (.uncached_input | near((60 * 1 + 20 * 5) / 1000000)) and
              (.cache_read | near((28 * 0.1 + 4 * 2) / 1000000))
             else
              .audio_cache_read_tokens == null and
              (.audio_input // 0) == 0 and (.audio_cache_read // 0) == 0 and
              (.applied_audio_input_per_1m // 0) == 0 and (.applied_audio_cache_read_per_1m // 0) == 0 and
              (.uncached_input | near(80 * 1 / 1000000)) and (.cache_read | near(32 * 0.1 / 1000000))
             end) and
            (if .audio_output_tokens != null then
              .audio_output_tokens == 3 and .applied_audio_output_per_1m == 10 and
              (.audio_output | near(3 * 10 / 1000000)) and
              (.output | near((5 * 2 + 3 * 10) / 1000000))
             else
              (.audio_output // 0) == 0 and (.applied_audio_output_per_1m // 0) == 0 and
              (.output | near(8 * 2 / 1000000))
             end) and
            (.cache_write | near(16 * 1.25 / 1000000)))
         end) and
        (.cost | (.total - (.uncached_input + .cache_read + .cache_write + .output) | fabs) < 0.000000000001)
      ' "$events_file" >/dev/null; then
        echo "${protocol} 的图像、音频或缓存 TTL 明细与计费不正确。" >&2
        return 1
      fi
    done
  done
}

assert_billing_entry() {
  local port="$1"
  local expected_count="$2"
  local client="$3"
  local upstream="$4"
  local billing_model="$5"
  local upstream_models="$6"
  local request_events_file="$7"
  local response_file="$8"
  local stream="$9"
  local expected_credential expected_executor expected_uncached expected_cache_write usage input output entry_file
  local billed_uncached billed_cache_read billed_cache_write billed_input billed_output
  expected_credential="$(provider_credential "$upstream")"
  case "$upstream" in
    chat) expected_executor="OpenAICompatExecutor" ;;
    responses) expected_executor="CodexExecutor" ;;
    anthropic) expected_executor="ClaudeExecutor" ;;
    gemini) expected_executor="GeminiExecutor" ;;
  esac
  entry_file="${request_events_file%.json}-entry.json"
  if ! wait_for_event_count "$port" "$expected_count" "$request_events_file"; then
    echo "用例：${client} → ${upstream}。" >&2
    return 1
  fi
  jq -e '.entries[0]' "$request_events_file" >"$entry_file"
  if ! jq -e \
    --arg upstream_models "$upstream_models" \
    --arg billing_model "$billing_model" \
    --arg executor_type "$expected_executor" \
    --arg credential "$expected_credential" '
      (.upstream_model as $actual | ($upstream_models | split(",") | index($actual)) != null) and
      .billing_model == $billing_model and
      .executor_type == $executor_type and
      .failed == false and
      .credential == $credential and
      .accounting_quality == "complete" and
      .price_source == "custom" and
      .cost.currency == "USD" and .cost.total > 0
    ' "$entry_file" >/dev/null; then
    echo "${client} → ${upstream} 的模型、凭证、usage 或定价不正确。" >&2
    return 1
  fi

  IFS=$'\t' read -r billed_uncached billed_cache_read billed_cache_write billed_output < <(
    jq -er '.cost | [
      .uncached_input_tokens, .cache_read_tokens, .cache_write_tokens, .billed_output_tokens
    ] | @tsv' "$entry_file"
  )
  expected_cache_write="$expected_cache_write_tokens"
  if [[ "$upstream" == "gemini" ]]; then
    expected_cache_write=0
  fi
  expected_uncached=$((expected_input_tokens - expected_cache_read_tokens - expected_cache_write))
  if [[ "$billed_uncached" != "$expected_uncached" ||
    "$billed_cache_read" != "$expected_cache_read_tokens" ||
    "$billed_cache_write" != "$expected_cache_write" ||
    "$billed_output" != "$expected_output_tokens" ]]; then
    echo "${client} → ${upstream} 的计费 usage 桶不符合上游响应。" >&2
    return 1
  fi
  # Cross-protocol translators may merge cache buckets in the client-facing
  # schema. Only a same-protocol response can be compared bucket-for-bucket via
  # its aggregate totals; the upstream-specific assertion above is authoritative
  # for every conversion.
  if [[ "$client" != "$upstream" ]]; then
    return
  fi
  usage="$(extract_downstream_usage "$client" "$stream" "$response_file")"
  IFS=$'\t' read -r input output <<<"$usage"
  billed_input=$((billed_uncached + billed_cache_read + billed_cache_write))
  if [[ "$input" != "$billed_input" || "$output" != "$billed_output" ]]; then
    echo "${client} 直通响应与计费 usage 不一致。" >&2
    return 1
  fi
}

# assert_route_model_policy binds a route that does not allow the model this
# suite calls, and asserts the request is refused before it can reach
# an upstream: 403 in the client's own error shape, no request event, and one
# line in the plugin log, which is the only record such a request leaves.
assert_route_model_policy() {
  local port="$1"
  local runtime_dir="$2"
  local expected_count="$3"
  local scope route body http_status response_file request_events_file plugin_logs_file

  response_file="$runtime_dir/responses/model-blocked.json"
  request_events_file="$runtime_dir/route-policy-request-events.json"
  plugin_logs_file="$runtime_dir/route-policy-plugin-logs.json"

  # Synchronize the Key list the way the panel does, so this holds whether or
  # not traffic has already created the record.
  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/keys/sync" \
    -H "Content-Type: application/json" \
    --data '{"keys":["e2e-downstream-key"]}' \
    >/dev/null
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$runtime_dir/access.json"
  scope="$(jq -er 'first(.keys[] | select(.in_config) | .scope)' "$runtime_dir/access.json")"
  if ! jq -e --arg scope "$scope" 'first(.keys[] | select(.scope == $scope)) | all(.route_bindings[]; length == 0)' \
    "$runtime_dir/access.json" >/dev/null; then
    echo "未绑定路由的 API Key 仍然受到限制。" >&2
    return 1
  fi

  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data '{"name":"e2e-限定路由","rule":{"models":["codex/gpt-5.6-sol"],"credential_ids":[],"credential_providers":[]}}' \
	>"$runtime_dir/route.json"
  route="$(jq -er '.route.id' "$runtime_dir/route.json")"
  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/keys/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" --arg route "$route" '{scope: $scope, bindings: {route_ids:[$route],models:[],credential_ids:[],credential_providers:[{source:"ai-providers",provider:"openai-compatible-dummy-chat-e2e"}]}}')" \
    >/dev/null

  # A thinking suffix is a request option rather than a model of its own, so it
  # is no way around the refusal, and the refusal names the base model.
  for requested in "gpt-5.6-sol" "gpt-5.6-sol(high)" "gpt-5.6-sol(max)"; do
    http_status="$(curl -sS --max-time 30 \
      -H "Content-Type: application/json" \
      -H "Authorization: Bearer e2e-downstream-key" \
      --data "$(request_body chat "$requested" false "Reply with exactly OK.")" \
      --output "$response_file" \
      --write-out '%{http_code}' \
      "http://127.0.0.1:$port/v1/chat/completions")"
    if [[ "$http_status" != "403" ]]; then
      echo "无权使用的模型 ${requested} 返回 HTTP ${http_status}，预期 403。" >&2
      return 1
    fi
    if ! jq -e --arg model "gpt-5.6-sol" '
        .error.type == "permission_error" and .error.code == "insufficient_quota"
        and (.error.message | contains("\"" + $model + "\""))' "$response_file" >/dev/null; then
      echo "模型拦截 ${requested} 的错误内容不正确：$(jq -c '.' "$response_file")" >&2
      return 1
    fi
  done

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$request_events_file"
  if [[ "$(jq -er '.entries | length' "$request_events_file")" != "$expected_count" ]]; then
    echo "被拦截的请求进入了请求事件。" >&2
    return 1
  fi
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/plugin-logs?level=debug" >"$plugin_logs_file"
  if ! jq -e --arg model "gpt-5.6-sol" '
      [.entries[]
        | select(.level == "debug" and (.message | startswith("route ")))
        | (.message | ltrimstr("route ") | fromjson)
        | select(.model == $model and .model_result == "deny" and .credential_result == "not_reached")]
      | length == 3' "$plugin_logs_file" >/dev/null; then
    echo "插件日志缺少合并后的模型路由记录：$(jq -c '.entries' "$plugin_logs_file")" >&2
    return 1
  fi

  # Clear the routing restrictions. The request that follows has to be billed
  # exactly like any other.
  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/keys/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{scope: $scope, bindings: {}}')" \
    >/dev/null
  management_call DELETE "$port" "/v0/management/plugins/cpa-key-billing/routes?id=$route" >/dev/null

  body="$(request_body chat "gpt-5.6-sol" false "Reply with exactly OK.")"
  api_call "$port" "模型拦截解除后：OpenAI Chat → OpenAI Chat 非流式" \
    "/v1/chat/completions" "$body" chat "$runtime_dir/responses/model-restored.json"
  assert_billing_entry "$port" "$((expected_count + 1))" chat chat \
    "gpt-5.6-sol" "gpt-5.6-sol" "$runtime_dir/model-restored-request-events.json" \
    "$runtime_dir/responses/model-restored.json" false
}

# Admission refuses a request whose allowed credentials do not serve its model.
readonly unserved_route_message='None of the upstream credentials allowed by this API key'"'"'s routing rules serves model "e2e-credential-route".'

# Deny-only policies, direct allow conflicts, and exact exclusions must affect
# the real host candidate set and leave no usage records for refused requests.
assert_route_blacklist_policy() {
  local port="$1" runtime_dir="$2" expected_count="$3"
  local scope route denied_ref body http_status requested
  local events_file="$runtime_dir/blacklist-events.json"
  local response_file="$runtime_dir/responses/blacklist-blocked.json"
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$runtime_dir/blacklist-keys.json"
  scope="$(jq -er 'first(.keys[] | select(.in_config)).scope' "$runtime_dir/blacklist-keys.json")"
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/credentials" >"$runtime_dir/blacklist-credentials.json"
  denied_ref="$(jq -er 'first(.credentials[] | select(.provider == "openai-compatible-route-denied-e2e")).ref' "$runtime_dir/blacklist-credentials.json")"
  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{name:"e2e-黑名单",scopes:[$scope],rule:{denied_credential_providers:[{source:"ai-providers",provider:"openai-compatible-route-denied-e2e"}]}}')" \
    >"$runtime_dir/blacklist-route.json"
  route="$(jq -er '.route.id' "$runtime_dir/blacklist-route.json")"
  body="$(request_body chat "e2e-credential-route" false "Reply with exactly OK.")"
  api_call "$port" "纯黑名单：排除 blocked 类别" "/v1/chat/completions" "$body" chat "$runtime_dir/responses/blacklist-provider.json"
  wait_for_event_count "$port" "$((expected_count + 1))" "$events_file"
  if ! jq -e '.entries[0].provider == "openai-compatible-route-allowed-e2e" and .entries[0].failed == false' "$events_file" >/dev/null; then
    echo "纯类别黑名单未限制候选集。" >&2
    return 1
  fi

  management_call PATCH "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg id "$route" --arg ref "$denied_ref" '{id:$id,rule:{credential_providers:[{source:"ai-providers",provider:"openai-compatible-route-allowed-e2e"},{source:"ai-providers",provider:"openai-compatible-route-denied-e2e"}],denied_credential_ids:[$ref]}}')" >/dev/null
  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/keys/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" --arg route "$route" --arg ref "$denied_ref" '{scope:$scope,bindings:{route_ids:[$route],credential_ids:[$ref]}}')" >/dev/null
  api_call "$port" "整类白名单：指定凭证黑名单优先于 Key 直接白名单" "/v1/chat/completions" "$body" chat "$runtime_dir/responses/blacklist-exact.json"
  wait_for_event_count "$port" "$((expected_count + 2))" "$events_file"
  if ! jq -e '.entries[0].provider == "openai-compatible-route-allowed-e2e" and .entries[0].failed == false' "$events_file" >/dev/null; then
    echo "指定凭证黑名单被白名单覆盖。" >&2
    return 1
  fi

  management_call PATCH "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg id "$route" '{id:$id,rule:{denied_credential_providers:[{source:"ai-providers",provider:"openai-compatible-route-allowed-e2e"},{source:"ai-providers",provider:"openai-compatible-route-denied-e2e"}]}}')" >/dev/null
  http_status="$(curl -sS --max-time 30 -H "Content-Type: application/json" -H "Authorization: Bearer e2e-downstream-key" --data "$body" --output "$response_file" --write-out '%{http_code}' "http://127.0.0.1:$port/v1/chat/completions")"
  if [[ "$http_status" != "403" ]] || ! jq -e --arg message "$unserved_route_message" '.error.message == $message' "$response_file" >/dev/null; then
    echo "全部候选被黑名单排除后未返回 403：HTTP $http_status $(jq -c '.' "$response_file")" >&2
    return 1
  fi

  management_call PATCH "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg id "$route" '{id:$id,rule:{denied_models:["gpt-5.6-sol"]}}')" >/dev/null
  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/keys/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" --arg route "$route" '{scope:$scope,bindings:{route_ids:[$route],models:["gpt-5.6-sol"]}}')" >/dev/null
  for requested in "gpt-5.6-sol" "gpt-5.6-sol(high)" "gpt-5.6-sol(max)"; do
    http_status="$(curl -sS --max-time 30 -H "Content-Type: application/json" -H "Authorization: Bearer e2e-downstream-key" --data "$(request_body chat "$requested" false "Reply with exactly OK.")" --output "$response_file" --write-out '%{http_code}' "http://127.0.0.1:$port/v1/chat/completions")"
    if [[ "$http_status" != "403" ]] || ! jq -e '(.error.message | contains("denied by a routing rule"))' "$response_file" >/dev/null; then
      echo "模型黑名单被直接白名单或推理后缀绕过：$requested。" >&2
      return 1
    fi
  done
  account_call "$port" "/v0/resource/plugins/cpa-key-billing/routing" >"$runtime_dir/blacklist-account.json"
  if ! jq -e '.models == ["gpt-5.6-sol"] and .denied_models == ["gpt-5.6-sol"]' "$runtime_dir/blacklist-account.json" >/dev/null; then
    echo "账户权限没有保留黑白名单冲突语义。" >&2
    return 1
  fi
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$events_file"
  if [[ "$(jq -er '.entries | length' "$events_file")" != "$((expected_count + 2))" ]]; then
    echo "黑名单拦截进入了计费用量。" >&2
    return 1
  fi
  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/keys/routes" -H "Content-Type: application/json" --data "$(jq -nc --arg scope "$scope" '{scope:$scope,bindings:{}}')" >/dev/null
  management_call DELETE "$port" "/v0/management/plugins/cpa-key-billing/routes?id=$route" >/dev/null
}

catalog_ids() {
  local port="$1"
  local path="$2"
  local filter="$3"
  shift 3
  curl -fsS --max-time 30 "$@" "http://127.0.0.1:$port$path" | jq -c "$filter | sort"
}

# Model catalogs list only the models a key's routing rules let it call, in
# every catalog format. Management panels and explicit requests always see
# every model.
assert_model_catalog_filter() {
  local port="$1"
  local expected format path filter full filtered panel_header panel
  local -a auth

  for format in openai claude gemini codex; do
    auth=(-H "Authorization: Bearer e2e-downstream-key")
    path="/v1/models"
    case "$format" in
      openai) filter='[.data[].id]' ;;
      claude)
        auth=(-H "x-api-key: e2e-downstream-key" -H "anthropic-version: 2023-06-01")
        filter='[.data[].id | if startswith("claude-fable-5-dd-") then ltrimstr("claude-fable-5-dd-") | explode | reverse | implode else . end]'
        ;;
      gemini)
        auth=(-H "x-goog-api-key: e2e-downstream-key")
        path="/v1beta/models"
        filter='[.models[].name | ltrimstr("models/")]'
        ;;
      codex)
        path="/v1/models?client_version=0.130.0"
        filter='[.models[].slug]'
        ;;
    esac
    full="$(catalog_ids "$port" "$path" "$filter" "${auth[@]}" -H "X-CPA-Key-Billing-Models: all")"
    filtered="$(catalog_ids "$port" "$path" "$filter" "${auth[@]}")"
    expected="$(jq -c 'map(select(. == "e2e-credential-route"))' <<<"$full")"
    if [[ "$filtered" != "$expected" ]]; then
      echo "${format} 模型列表过滤结果不符：实际 ${filtered}，应为 ${expected}。" >&2
      return 1
    fi
    for panel_header in "Referer: http://127.0.0.1:$port/management.html" "User-Agent: Oh-My-CPA/0.1.0"; do
      panel="$(catalog_ids "$port" "$path" "$filter" "${auth[@]}" -H "$panel_header")"
      if [[ "$panel" != "$full" ]]; then
        echo "${format} 管理面板模型列表不符（${panel_header}）：实际 ${panel}，应为 ${full}。" >&2
        return 1
      fi
    done
  done
  log_step "四种模型列表均按路由规则过滤，管理面板仍为完整列表"
}

# Verify that a source-qualified Provider rule and an exact-Credential rule both
# narrow CPA's candidate set instead of merely changing what the UI displays.
assert_route_credential_policy() {
  local port="$1"
  local runtime_dir="$2"
  local expected_count="$3"
  local scope route allowed_ref body http_status response_file etag
  local access_file events_file plugin_logs_file headers_file

  headers_file="$runtime_dir/openai-compatibility-headers.txt"
  access_file="$runtime_dir/credential-route-access.json"
  events_file="$runtime_dir/credential-route-events.json"
  plugin_logs_file="$runtime_dir/credential-route-plugin-logs.json"

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$access_file"
  scope="$(jq -er 'first(.keys[] | select(.in_config) | .scope)' "$access_file")"
  # The requested model is granted directly on the key and deliberately absent
  # from the route. Provider and exact-credential limits must still apply.
  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{name:"e2e-凭证路由",rule:{models:["e2e-other-route-model"],credential_ids:[],credential_providers:[{source:"ai-providers",provider:"openai-compatible-route-allowed-e2e"}]},scopes:[$scope]}')" \
    >"$runtime_dir/credential-route.json"
  route="$(jq -er '.route.id' "$runtime_dir/credential-route.json")"
  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/keys/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" --arg route "$route" '{scope:$scope,bindings:{route_ids:[$route],models:["e2e-credential-route"],credential_ids:[],credential_providers:[]}}')" \
    >/dev/null
  assert_model_catalog_filter "$port"

  body="$(request_body chat "e2e-credential-route" false "Reply with exactly OK.")"
  api_call "$port" "凭证类别路由：仅允许 route-allowed-e2e" \
    "/v1/chat/completions" "$body" chat "$runtime_dir/responses/credential-provider-route.json"
  wait_for_event_count "$port" "$((expected_count + 1))" "$events_file"
  if ! jq -e '
      .entries[0] |
      .provider == "openai-compatible-route-allowed-e2e" and
      .billing_model == "e2e-credential-route" and
      .executor_type == "OpenAICompatExecutor" and .failed == false
    ' "$events_file" >/dev/null; then
    echo "凭证类别路由选择了错误的 Provider：$(jq -c '.entries[0]' "$events_file")" >&2
    return 1
  fi

  # The host reports config-backed keys before the admin page syncs their
  # names, so the inventory already holds the opaque reference.
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/credentials" >"$access_file"
  allowed_ref="$(jq -er 'first(.credentials[] | select(.source == "ai-providers" and .provider == "openai-compatible-route-allowed-e2e")).ref' "$access_file")"
  # The admin page syncs configured entries by their host auth index; a synced
  # entry must take the runtime identity the scheduler sees.
  management_call GET "$port" "/v8/management/config/api-keys/openai-compatibility" \
    --dump-header "$headers_file" >"$runtime_dir/openai-compatibility.json"
  # Conditional writes of this configuration need a strong ETag; W/ marks a weak one.
  etag="$(awk 'tolower($1) == "etag:" {gsub(/\r/, "", $2); print $2}' "$headers_file" | tail -n 1)"
  if [[ "$etag" != '"'?*'"' ]]; then
    echo "v8 上游配置查询未返回强 ETag：${etag:-无}" >&2
    return 1
  fi
  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/credentials/sync" \
    -H "Content-Type: application/json" \
    --data "$(jq -c '{credentials: [.[] | select(.name == "route-allowed-e2e") | .keys[0] |
      {config_ref: ("sha256:" + "0" * 64), provider: "openai-compatible-route-allowed-e2e", auth_index, key_preview: "e2e-ro…1111"}]}' \
      "$runtime_dir/openai-compatibility.json")" >"$access_file"
  if ! jq -e --arg ref "$allowed_ref" '
      [.credentials[] | select(.provider == "openai-compatible-route-allowed-e2e")] |
      length == 1 and .[0].ref == $ref and .[0].display_name == "e2e-ro…1111"
    ' "$access_file" >/dev/null; then
    echo "同步的配置型凭证未使用宿主的运行时标识：$(jq -c '.credentials' "$access_file")" >&2
    return 1
  fi
  management_call PATCH "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg id "$route" --arg ref "$allowed_ref" '{id:$id,rule:{models:["e2e-other-route-model"],credential_ids:[$ref],credential_providers:[]}}')" \
    >/dev/null

  api_call "$port" "指定凭证路由：仅允许 route-allowed-e2e" \
    "/v1/chat/completions" "$body" chat "$runtime_dir/responses/credential-exact-route.json"
  wait_for_event_count "$port" "$((expected_count + 2))" "$events_file"
  if ! jq -e '
      [.entries[] | select(.billing_model == "e2e-credential-route")] as $rows |
      ($rows | length) == 2 and all($rows[]; .provider == "openai-compatible-route-allowed-e2e")
    ' "$events_file" >/dev/null; then
    echo "指定凭证路由未稳定限制候选集：$(jq -c '.entries' "$events_file")" >&2
    return 1
  fi

  management_call PATCH "$port" "/v0/management/plugins/cpa-key-billing/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg id "$route" '{id:$id,rule:{models:["e2e-other-route-model"],credential_ids:[],credential_providers:[{source:"ai-providers",provider:"openai-compatible-route-missing-e2e"}]}}')" \
    >/dev/null
  response_file="$runtime_dir/responses/credential-route-blocked.json"
  http_status="$(curl -sS --max-time 30 \
    -H "Content-Type: application/json" \
    -H "Authorization: Bearer e2e-downstream-key" \
    --data "$body" \
    --output "$response_file" \
    --write-out '%{http_code}' \
    "http://127.0.0.1:$port/v1/chat/completions")"
  if [[ "$http_status" != "403" ]] || ! jq -e --arg message "$unserved_route_message" '
      .error.type == "permission_error" and .error.message == $message
    ' "$response_file" >/dev/null; then
    echo "没有合格凭证时未按预期返回 403：HTTP $http_status $(jq -c '.' "$response_file")" >&2
    return 1
  fi
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$events_file"
  if [[ "$(jq -er '.entries | length' "$events_file")" != "$((expected_count + 2))" ]]; then
    echo "凭证路由拦截进入了请求事件。" >&2
    return 1
  fi

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/plugin-logs" >"$plugin_logs_file"
  if ! jq -e '
      [.entries[]
        | select(.message | startswith("route "))
        | (.message | ltrimstr("route ") | fromjson)
        | select(.model == "e2e-credential-route")] as $rows |
      ($rows | length) == 3 and
      ([ $rows[] | select(.status == 200) ] | length) == 2 and
      ([ $rows[] | select(.status == 403 and .credential_result == "no_credential") ] | length) == 1 and
      all($rows[] | select(.status == 200);
        .model_result == "allow" and .credential_policy == "restricted" and .credential_result == "allow" and
        ((.selected_credential // "") | length) > 0 and
        ((.selected_credential // "") | contains("上游凭证") | not))
    ' "$plugin_logs_file" >/dev/null; then
    echo "插件日志缺少凭证路由校验结果：$(jq -c '.entries' "$plugin_logs_file")" >&2
    return 1
  fi

  management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/keys/routes" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{scope:$scope,bindings:{}}')" \
    >/dev/null
  management_call DELETE "$port" "/v0/management/plugins/cpa-key-billing/routes?id=$route" >/dev/null
}

# Hold one SSE request open, verify a second request is refused, then verify the
# slot is released when the first request completes.
assert_concurrency_limit() {
  local port="$1"
  local runtime_dir="$2"
  local expected_count="$3"
  local scope body endpoint hold_pid attempt current http_status retry_after actual_count
  local access_file response_file blocked_file headers_file request_events_file request_log

  access_file="$runtime_dir/concurrency-access.json"
  response_file="$runtime_dir/responses/concurrency-held.sse"
  blocked_file="$runtime_dir/responses/concurrency-blocked.json"
  headers_file="$runtime_dir/concurrency-blocked-headers.txt"
  request_events_file="$runtime_dir/concurrency-request-events.json"
  request_log="$runtime_dir/responses/concurrency-held.log"

  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/keys/sync" \
    -H "Content-Type: application/json" \
    --data '{"keys":["e2e-downstream-key"]}' \
    >/dev/null
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$access_file"
  scope="$(jq -er 'first(.keys[] | select(.in_config) | .scope)' "$access_file")"
  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/keys/concurrency" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{scope: $scope, concurrency_limit: 1}')" \
    >/dev/null

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$access_file"
  if ! jq -e --arg scope "$scope" '
      first(.keys[] | select(.scope == $scope)) |
      .concurrency_limit == 1 and .current_concurrency == 0
    ' "$access_file" >/dev/null; then
    echo "API Key 并发数保存结果不正确。" >&2
    return 1
  fi

  body="$(request_body responses "gpt-5.6-sol" true "E2E HOLD CONCURRENCY SLOT")"
  endpoint="$(client_endpoint responses "gpt-5.6-sol" true)"
  api_call "$port" "并发限制：保持 SSE 请求" "$endpoint" "$body" responses "$response_file" \
    >"$request_log" 2>&1 &
  hold_pid=$!

  current=0
  for ((attempt = 0; attempt < 100; attempt++)); do
    management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$access_file"
    current="$(jq -er --arg scope "$scope" 'first(.keys[] | select(.scope == $scope)).current_concurrency' "$access_file")"
    if [[ "$current" == "1" ]]; then
      break
    fi
    sleep 0.05
  done
  if [[ "$current" != "1" ]]; then
    echo "SSE 请求未占用 API Key 并发槽位。" >&2
    wait "$hold_pid" || cat "$request_log" >&2
    return 1
  fi

  body="$(request_body chat "gpt-5.6-sol" false "Reply with exactly OK.")"
  http_status="$(curl -sS --max-time 30 \
    -H "Content-Type: application/json" \
    -H "Authorization: Bearer e2e-downstream-key" \
    --data "$body" \
    --dump-header "$headers_file" \
    --output "$blocked_file" \
    --write-out '%{http_code}' \
    "http://127.0.0.1:$port/v1/chat/completions")"
  if [[ "$http_status" != "429" ]] || ! jq -e '
      .error.type == "rate_limit_error" and
      .error.code == "rate_limit_exceeded" and
      (.error.message | startswith("API key concurrency limit reached"))
    ' "$blocked_file" >/dev/null; then
    echo "并发饱和请求的响应不正确（HTTP ${http_status}）：$(jq -c '.' "$blocked_file")" >&2
    wait "$hold_pid" || true
    return 1
  fi
  retry_after="$(awk 'tolower($1) == "retry-after:" {gsub(/\r/, "", $2); print $2}' "$headers_file" | tail -n 1)"
  if [[ "$retry_after" != "1" ]]; then
    echo "并发饱和请求缺少 Retry-After: 1。" >&2
    wait "$hold_pid" || true
    return 1
  fi

  if ! wait "$hold_pid"; then
    cat "$request_log" >&2
    return 1
  fi
  current=1
  for ((attempt = 0; attempt < 100; attempt++)); do
    management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$access_file"
    current="$(jq -er --arg scope "$scope" 'first(.keys[] | select(.scope == $scope)).current_concurrency' "$access_file")"
    if [[ "$current" == "0" ]]; then
      break
    fi
    sleep 0.05
  done
  if [[ "$current" != "0" ]]; then
    echo "SSE 请求完成后 API Key 并发槽位未释放。" >&2
    return 1
  fi

  if ! wait_for_event_count "$port" "$((expected_count + 1))" "$request_events_file"; then
    return 1
  fi
  actual_count="$(jq -er '.entries | length' "$request_events_file")"
  if [[ "$actual_count" != "$((expected_count + 1))" ]]; then
    echo "并发拦截请求进入了请求事件。" >&2
    return 1
  fi

  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/keys/concurrency" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{scope: $scope, concurrency_limit: 0}')" \
    >/dev/null
}

# assert_quota_exhausted binds the downstream key to a plan one request is enough
# to spend, and asserts every client format is then refused before it can reach
# an upstream: 429 in the client's own error shape with a Retry-After hint,
# no request event, and one line in the plugin log — an exhausted key
# names itself once per cycle however often the client behind it retries.
assert_quota_exhausted() {
  local port="$1"
  local runtime_dir="$2"
  local expected_count="$3"
  local dimension="$4"
  local scope plan client endpoint body header_line http_status retry_after actual_count
  local response_file headers_file request_events_file plugin_logs_file
  local plan_name="e2e-额度计划-$dimension"
  local -a headers

  response_file="$runtime_dir/responses/quota-blocked.json"
  headers_file="$runtime_dir/quota-blocked-headers.txt"
  request_events_file="$runtime_dir/quota-request-events.json"
  plugin_logs_file="$runtime_dir/quota-plugin-logs.json"

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$runtime_dir/access.json"
  scope="$(jq -er 'first(.keys[] | select(.in_config) | .scope)' "$runtime_dir/access.json")"

  # A budget below what one request costs. Nothing has been spent when the
  # request below is admitted, which is what makes it the one that exhausts the
  # plan rather than the one that is refused.
  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/plans" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg name "$plan_name" --arg scope "$scope" --arg dimension "$dimension" \
      '{name: $name, currency: "CNY", windows: [
        {name: "Short", period_seconds: 3600}, {name: "Budget", period_seconds: 86400}
      ] | map(. + (if $dimension == "requests"
        then {cycle_anchor_at: ((now + .period_seconds / 2 | floor) | todateiso8601)} else {} end) + {
        amount: (if $dimension == "amount" then 0.0007 else 0 end),
        request_limit: (if $dimension == "requests" then 1 else 0 end),
        token_limit: (if $dimension == "tokens" then 1 else 0 end)
      }), scopes: [$scope]}')" \
    >"$runtime_dir/plan.json"
  plan="$(jq -er '.plan.id' "$runtime_dir/plan.json")"

  # The dummy provider's fixed usage costs more than this plan allows.
  body="$(request_body chat "gpt-5.6-sol" false "Reply with exactly OK.")"
  api_call "$port" "额度耗尽前：OpenAI Chat → OpenAI Chat 非流式" \
    "/v1/chat/completions" "$body" chat "$runtime_dir/responses/quota-spend.json"
  expected_count=$((expected_count + 1))
  assert_billing_entry "$port" "$expected_count" chat chat \
    "gpt-5.6-sol" "gpt-5.6-sol" "$runtime_dir/quota-spend-request-events.json" \
    "$runtime_dir/responses/quota-spend.json" false

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$runtime_dir/quota-access.json"
  if ! jq -e --arg scope "$scope" --arg dimension "$dimension" \
      --slurpfile events "$runtime_dir/quota-spend-request-events.json" '
      $events[0].entries[0].cost.total as $cost |
      first(.keys[] | select(.scope == $scope)) |
      (.windows | length == 2) and .blocked and
      ([.windows[].period_seconds] == [3600, 86400]) and
      all(.windows[]; .started and (.dimensions | length == 1) and
        .dimensions[0].metric == $dimension and .dimensions[0].blocked and
        .dimensions[0].remaining == 0 and
        (if $dimension == "amount" then .dimensions[0].currency == "CNY" and ((.dimensions[0].used - $cost * 7) | fabs) < 0.000000000001
         elif $dimension == "requests" then .dimensions[0].used == 1
         else .dimensions[0].used == ($events[0].entries[0].cost |
           .uncached_input_tokens + .cache_read_tokens + .cache_write_tokens + .billed_output_tokens) end))
    ' "$runtime_dir/quota-access.json" >/dev/null; then
    echo "多维度周期消费与单笔请求费用不一致。" >&2
    return 1
  fi

  # The model stays one the key may call, so only the exhausted budget can be
  # refusing these. Anthropic clients read an error envelope of their own; every
  # other client, Gemini included, reads the OpenAI-shaped one.
  for client in chat responses anthropic gemini; do
    headers=()
    while IFS= read -r header_line; do
      headers+=(-H "$header_line")
    done < <(client_headers "$client")
    body="$(request_body "$client" "gpt-5.6-sol" false "Reply with exactly OK.")"
    endpoint="$(client_endpoint "$client" "gpt-5.6-sol" false)"
    http_status="$(curl -sS --max-time 30 \
      "${headers[@]}" \
      --data "$body" \
      --dump-header "$headers_file" \
      --output "$response_file" \
      --write-out '%{http_code}' \
      "http://127.0.0.1:$port$endpoint")"
    if [[ "$http_status" != "429" ]]; then
      echo "额度耗尽后 ${client} 返回 HTTP ${http_status}，预期 429。" >&2
      return 1
    fi
    if ! jq -e --arg client "$client" --arg plan "$plan_name" --arg dimension "$dimension" '
        (if $client == "anthropic"
         then .type == "error" and .error.type == "rate_limit_error"
         else .error.type == "rate_limit_error" and .error.code == "rate_limit_exceeded"
         end)
        and (.error.message | startswith("API key subscription quota exhausted"))
        and (if $dimension == "amount" then (.error.message | contains("¥"))
             else (.error.message | contains($dimension + " ")) end)
        and (.error.message | contains("on plan \"" + $plan + "\""))
      ' "$response_file" >/dev/null; then
      echo "额度拦截 ${client} 的错误内容不正确：$(jq -c '.' "$response_file")" >&2
      return 1
    fi
    retry_after="$(awk 'tolower($1) == "retry-after:" {gsub(/\r/, "", $2); print $2}' "$headers_file" | tail -n 1)"
    if [[ -z "$retry_after" ]] || (( retry_after <= 0 )); then
      echo "额度拦截 ${client} 缺少 Retry-After 响应头：${retry_after:-无}" >&2
      return 1
    fi
  done

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$request_events_file"
  actual_count="$(jq -er '.entries | length' "$request_events_file")"
  if [[ "$actual_count" != "$expected_count" ]]; then
    echo "被额度拦截的请求进入了请求事件：${actual_count}，预期 ${expected_count}。" >&2
    return 1
  fi
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/plugin-logs" >"$plugin_logs_file"
  if ! jq -e --arg plan "$plan_name" '[.entries[] | select(.level == "info" and (.message | startswith("Quota blocked: ")) and (.message | contains($plan)))] | length == 1' \
    "$plugin_logs_file" >/dev/null; then
    echo "插件日志的额度拦截记录数量不正确：$(jq -c '[.entries[] | select(.message | startswith("Quota blocked: "))]' "$plugin_logs_file")" >&2
    return 1
  fi

  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/keys/reset" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{mode: "all", scopes: [$scope]}')" >/dev/null
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/keys" >"$runtime_dir/quota-reset.json"
  if ! jq -e --arg scope "$scope" --arg dimension "$dimension" --slurpfile before "$runtime_dir/quota-access.json" '
      first($before[0].keys[] | select(.scope == $scope)) as $old |
      first(.keys[] | select(.scope == $scope)) |
      (.blocked | not) and all(.windows[]; all(.dimensions[]; .used == 0)) and
      (if $dimension == "requests"
       then [.windows[].end_at] == [$old.windows[].end_at] and all(.windows[]; .started)
       else all(.windows[]; .started | not) end)
    ' "$runtime_dir/quota-reset.json" >/dev/null; then
    echo "重置额度改变了周期安排或未清零消费。" >&2
    return 1
  fi

  body="$(request_body chat "gpt-5.6-sol" false "Reply with exactly OK.")"
  api_call "$port" "额度拦截解除后：OpenAI Chat → OpenAI Chat 非流式" \
    "/v1/chat/completions" "$body" chat "$runtime_dir/responses/quota-restored.json"
  assert_billing_entry "$port" "$((expected_count + 1))" chat chat \
    "gpt-5.6-sol" "gpt-5.6-sol" "$runtime_dir/quota-restored-request-events.json" \
    "$runtime_dir/responses/quota-restored.json" false
  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/keys/unbind" \
    -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{scope: $scope}')" \
    >/dev/null
  management_call DELETE "$port" "/v0/management/plugins/cpa-key-billing/plans?id=$plan" >/dev/null
}

assert_shared_quota() {
  local port="$1" runtime_dir="$2" key body status scope
  local api="/v0/management/plugins/cpa-key-billing"
  local keys_file="$runtime_dir/shared-keys.json"
  local configured_keys_file="$runtime_dir/configured-keys.json"
  # The admin page synchronizes the key array CPA's v8 configuration returns.
  management_call GET "$port" "/v8/management/config/access/api-keys" >"$configured_keys_file"
  if ! jq -e '. == ["e2e-downstream-key", "e2e-shared-key"]' "$configured_keys_file" >/dev/null; then
    echo "v8 下游 Key 列表与测试配置的两条虚拟 Key 不一致。" >&2
    return 1
  fi
  management_call POST "$port" "$api/keys/sync" -H "Content-Type: application/json" \
    --data "$(jq -c '{keys: .}' "$configured_keys_file")" >/dev/null
  management_call GET "$port" "$api/keys" >"$keys_file"
  management_call POST "$port" "$api/plans" -H "Content-Type: application/json" \
    --data "$(jq -c '{id:"shared-e2e", name:"Shared", shared_quota:true,
      windows:[{name:"Hourly", period_seconds:3600, request_limit:2, token_limit:100000,
        amount:10, cycle_anchor_at:((now + 1800 | floor) | todateiso8601)}],
      scopes:[.keys[] | select(.in_config) | .scope]}' "$keys_file")" >/dev/null
  body="$(request_body chat "gpt-5.6-sol" false "Reply with exactly OK.")"
  for key in e2e-downstream-key e2e-shared-key; do
    status="$(curl -sS --max-time 30 -H "Content-Type: application/json" -H "Authorization: Bearer $key" \
      --data "$body" --output "$runtime_dir/responses/shared-spend.json" --write-out '%{http_code}' \
      "http://127.0.0.1:$port/v1/chat/completions")"
    if [[ "$status" != "200" ]]; then
      echo "共享额度未耗尽时的请求失败：HTTP $status" >&2
      return 1
    fi
    sleep "$usage_settle_seconds"
  done
  management_call GET "$port" "$api/keys" >"$keys_file"
  if ! jq -e '[.keys[] | select(.plan_id == "shared-e2e")] |
      length == 2 and all(.[]; .shared_quota and .blocked and
        all(.windows[].dimensions[] | select(.metric == "requests"); .used == 2))' "$keys_file" >/dev/null; then
    echo "多个 Key 未累计扣减共享额度" >&2
    return 1
  fi
  management_call GET "$port" "$api/events?limit=2" >"$runtime_dir/shared-events.json"
  if ! jq -e '.entries | length == 2 and (map(.scope) | unique | length == 2)' "$runtime_dir/shared-events.json" >/dev/null; then
    echo "共享额度丢失了各 Key 的独立用量记录" >&2
    return 1
  fi
  for key in e2e-downstream-key e2e-shared-key; do
    status="$(curl -sS --max-time 30 -H "Content-Type: application/json" -H "Authorization: Bearer $key" \
      --data "$body" --output "$runtime_dir/responses/shared-blocked.json" --write-out '%{http_code}' \
      "http://127.0.0.1:$port/v1/chat/completions")"
    if [[ "$status" != "429" ]]; then
      echo "共享额度耗尽后未统一拦截：HTTP $status" >&2
      return 1
    fi
  done
  scope="$(jq -er 'first(.keys[] | select(.plan_id == "shared-e2e")).scope' "$keys_file")"
  management_call POST "$port" "$api/keys/reset" -H "Content-Type: application/json" \
    --data "$(jq -nc --arg scope "$scope" '{mode:"all",scopes:[$scope]}')" >/dev/null
  management_call GET "$port" "$api/keys" >"$keys_file"
  if ! jq -e '[.keys[] | select(.plan_id == "shared-e2e")] |
      length == 2 and all(.[]; (.blocked | not) and all(.windows[].dimensions[]; .used == 0))' "$keys_file" >/dev/null; then
    echo "单 Key 重置未清零整个共享额度池" >&2
    return 1
  fi
  management_call DELETE "$port" "$api/plans?id=shared-e2e" >/dev/null
}

assert_headless_price_admission() {
  local port="$1" runtime_dir="$2" client header_line body endpoint http_status
  local -a headers
  # This registered test model has no custom or models.dev reference price. No panel, model
  # price setup or key synchronization has happened yet.
  for client in chat responses anthropic gemini; do
    headers=()
    while IFS= read -r header_line; do
      headers+=(-H "$header_line")
    done < <(client_headers "$client")
    body="$(request_body "$client" "e2e-chat-to-chat-nonstream" false "Reply with exactly OK.")"
    endpoint="$(client_endpoint "$client" "e2e-chat-to-chat-nonstream" false)"
    http_status="$(curl -sS --max-time 30 "${headers[@]}" --data "$body" \
      --output "$runtime_dir/unpriced-$client.json" --write-out '%{http_code}' \
      "http://127.0.0.1:$port$endpoint")"
    if [[ "$http_status" != "503" ]] || ! jq -e '
      .error.type == "cpa_key_billing_error" and .error.code == "model_price_error" and
      .error.message == "Model e2e-chat-to-chat-nonstream has no configured price"
    ' "$runtime_dir/unpriced-$client.json" >/dev/null; then
      echo "未访问前端时的 ${client} 定价拦截失败，HTTP ${http_status}。" >&2
      return 1
    fi
  done
  log_step "未访问前端：4 种协议均拒绝未定价模型"
}

# allow_unpriced_models admits a model without a price and records its usage at
# zero cost; turning it off refuses the model again.
assert_unpriced_model_policy() {
  local port="$1" runtime_dir="$2" enabled attempts previous_updates updates count body header_line http_status
  local -a headers
  local model="e2e-chat-to-chat-nonstream"
  local events_file="$runtime_dir/unpriced-policy-events.json"
  local logs_file="$runtime_dir/unpriced-policy-logs.json"
  local response_file="$runtime_dir/responses/unpriced-refused.json"
  management_call DELETE "$port" "/v0/management/plugins/cpa-key-billing/prices?model_id=$model" >/dev/null
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$events_file"
  count="$(jq -er '.entries | length' "$events_file")"
  body="$(request_body chat "$model" false "Reply with exactly OK.")"

  for enabled in true false; do
    management_call GET "$port" "/v0/management/plugins/cpa-key-billing/plugin-logs" >"$logs_file"
    previous_updates="$(jq '[.entries[] | select(.message == "Configuration updated: enabled")] | length' "$logs_file")"
    management_call PATCH "$port" "/v8/management/config/plugins/configs/cpa-key-billing" \
      -H "Content-Type: application/json" --data "{\"allow_unpriced_models\":$enabled}" >/dev/null
    # The host reloads configuration asynchronously; wait for the plugin to apply it.
    attempts=0
    while (( attempts < 100 )); do
      management_call GET "$port" "/v0/management/plugins/cpa-key-billing/plugin-logs" >"$logs_file"
      updates="$(jq '[.entries[] | select(.message == "Configuration updated: enabled")] | length' "$logs_file")"
      if (( updates > previous_updates )); then
        break
      fi
      attempts=$((attempts + 1))
      sleep 0.1
    done
    if (( attempts == 100 )); then
      echo "等待 allow_unpriced_models=$enabled 配置生效超时。" >&2
      return 1
    fi
    if [[ "$enabled" == "true" ]]; then
      api_call "$port" "未定价模型放行：OpenAI Chat 非流式" "/v1/chat/completions" "$body" chat \
        "$runtime_dir/responses/unpriced-admitted.json"
      count=$((count + 1))
      wait_for_event_count "$port" "$count" "$events_file"
      if ! jq -e --arg model "$model" '
        .entries[0] |
        .billing_model == $model and .price_source == "none" and .failed == false and
        .cost.total == 0 and .cost.uncached_input_tokens == 80 and .cost.cache_read_tokens == 32 and
        .cost.cache_write_tokens == 16 and .cost.billed_output_tokens == 8
      ' "$events_file" >/dev/null; then
        echo "未定价模型的用量或零费用记账不正确。" >&2
        return 1
      fi
      continue
    fi
    headers=()
    while IFS= read -r header_line; do
      headers+=(-H "$header_line")
    done < <(client_headers chat)
    http_status="$(curl -sS --max-time 30 "${headers[@]}" --data "$body" \
      --output "$response_file" --write-out '%{http_code}' "http://127.0.0.1:$port/v1/chat/completions")"
    if [[ "$http_status" != "503" ]] || ! jq -e '.error.code == "model_price_error"' "$response_file" >/dev/null; then
      echo "关闭 allow_unpriced_models 后未定价模型未被拒绝，HTTP ${http_status}。" >&2
      return 1
    fi
  done
  log_ok "未定价开关：开启后放行并按零费用记账，关闭后恢复拒绝"
}

assert_reference_price_billing() {
  local port="$1" runtime_dir="$2" body count stream model requested_model response_name
  local prices_file="$runtime_dir/reference-prices.json"
  local events_file="$runtime_dir/reference-price-events.json"
  for model in "gpt-4o" "gpt-5.6-sol" "codex/gpt-5.6-sol"; do
    management_call DELETE "$port" "/v0/management/plugins/cpa-key-billing/prices?model_id=$model" >/dev/null
  done
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$events_file"
  count="$(jq -er '.entries | length' "$events_file")"
  for model in "gpt-4o" "codex/gpt-5.6-sol"; do
    requested_model="$model"
    if [[ "$model" == codex/* ]]; then
      requested_model="$model(xhigh)"
    fi
    response_name="${model//\//-}"
    management_call GET "$port" "/v0/management/plugins/cpa-key-billing/prices?model=$requested_model&include_custom=false" >"$prices_file"
    if ! jq -e 'length == 1 and .[0].source == "reference"' "$prices_file" >/dev/null; then
      echo "模型 $requested_model 未匹配到 models.dev 参考价。" >&2
      return 1
    fi
    for stream in false true; do
      body="$(request_body chat "$requested_model" "$stream" "Reply with exactly OK.")"
      api_call "$port" "参考价准入与记账：$requested_model stream=$stream" \
        "/v1/chat/completions" "$body" chat "$runtime_dir/responses/reference-$response_name-$stream.json"
      count=$((count + 1))
      wait_for_event_count "$port" "$count" "$events_file"
      if ! jq -e --slurpfile prices "$prices_file" --arg model "$model" '
        $prices[0][0] as $price |
        ((80 * $price.input_per_1m +
          32 * ($price.cache_read_per_1m // $price.input_per_1m) +
          16 * ($price.cache_write_per_1m // $price.input_per_1m) +
          8 * $price.output_per_1m) / 1000000) as $expected |
        .entries[0] |
        .billing_model == $model and .price_source == "reference" and .failed == false and
        .cost.uncached_input_tokens == 80 and .cost.cache_read_tokens == 32 and
        .cost.cache_write_tokens == 16 and .cost.billed_output_tokens == 8 and
        ((.cost.total - $expected) | fabs) < 0.000000000001
      ' "$events_file" >/dev/null; then
        echo "参考价准入后的 usage.handle 计费不正确。" >&2
        return 1
      fi
    done
  done
  log_step "参考价已验证：普通模型及带前缀、思考后缀的模型，流式和非流式均按参考价记账"
}

assert_credential_connection_test() {
  local port="$1" runtime_dir="$2" auth_index count
  local events_file="$runtime_dir/connection-test-events.json"
  local response_file="$runtime_dir/responses/connection-test.json"
  management_call GET "$port" "/v8/management/config/api-keys/openai-compatibility" >"$runtime_dir/connection-test-providers.json"
  auth_index="$(jq -er '.[] | select(.name == "route-allowed-e2e") | .keys[0].auth_index' \
    "$runtime_dir/connection-test-providers.json")"
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$events_file"
  count="$(jq -er '.entries | length' "$events_file")"

  management_call POST "$port" "/v0/management/plugins/cpa-key-billing/credentials/test" \
    -H "Content-Type: application/json" --data "$(jq -nc --arg index "$auth_index" '{auth_index:$index}')" >"$response_file"
  if ! jq -e '.model == "e2e-credential-route"' "$response_file" >/dev/null; then
    echo "连接测试未使用凭证的首个模型：$(cat "$response_file")" >&2
    return 1
  fi
  wait_for_event_count "$port" "$((count + 1))" "$events_file"
  if ! jq -e --arg index "$auth_index" '
      .entries[0] | .scope == "" and .auth_index == $index and .billing_model == "e2e-credential-route" and .failed == false
    ' "$events_file" >/dev/null; then
    echo "连接测试请求未固定到所选凭证：$(jq -c '.entries[0]' "$events_file")" >&2
    return 1
  fi
  log_ok "连接测试：请求固定到所选凭证，并记为无 Key 请求"
}

run_target() {
  local target="$1"
  local index="$2"
  local port=$((base_port + index))
  local target_dir="$run_dir/target-$index"
  local host_dir="$target_dir/host"
  local runtime_dir="$target_dir/runtime"
  local api_key_json plugins_file quota_file quota_filter quota_label http_status prompt account_access_file account_prices_file account_events_file
  local client upstream stream endpoint body mode extension response_file request_events_file
  local client_label upstream_label mode_label request_number requested_model billing_model upstream_models model_id
  local model_case case_name actual_upstream_model expected_credential expected_uncached expected_cache_write
  local request_index expected_requests actual_requests matrix_index matrix_failed matrix_logs_ok matches usage input output
  local -a provider_cases model_cases matrix_pids matrix_labels matrix_clients matrix_upstreams matrix_streams
  local -a matrix_models matrix_upstream_models matrix_responses matrix_errors matrix_request_ok matrix_ok matrix_reasons
  mkdir -p "$host_dir" "$runtime_dir/plugins" "$runtime_dir/auth" "$runtime_dir/responses"

  log_stage "目标 $((index + 1))/${#targets[@]}：${target}"
  resolve_host "$target" "$host_dir"
  if [[ -z "$host_binary" || ! -x "$host_binary" ]]; then
    echo "CLIProxyAPI ${host_label} 缺少可执行文件：$host_binary" >&2
    return 1
  fi
  cp "$plugin_path" "$runtime_dir/plugins/cpa-key-billing.$plugin_extension"

  # The models and providers live in scripts/e2e_config.yaml; only runtime paths,
  # ports and the dummy credential are filled in here.
  api_key_json="$(printf '%s' "$upstream_api_key" | jq -Rs .)"
  sed \
    -e "s|__PORT__|$port|g" \
    -e "s|__RUNTIME_DIR__|$runtime_dir|g" \
    -e "s|__UPSTREAM_ORIGIN__|http://127.0.0.1:$upstream_port|g" \
    -e "s|__UPSTREAM_API_KEY__|$api_key_json|g" \
    "$script_dir/e2e_config.yaml" >"$runtime_dir/config.yaml"
  if grep -q '__[A-Z_]*__' "$runtime_dir/config.yaml"; then
    echo "配置模板存在未替换的占位符：$(grep -o '__[A-Z_]*__' "$runtime_dir/config.yaml" | sort -u | tr '\n' ' ')" >&2
    return 1
  fi
  chmod 600 "$runtime_dir/config.yaml"

  if ! port_available "$port"; then
    echo "测试端口已被占用：127.0.0.1:${port}。" >&2
    return 1
  fi
  log_step "启动 ${host_label}，监听 127.0.0.1:${port}"
  # The host auto-loads .env from its working directory. Keep it inside the
  # isolated test runtime so it cannot load private repository configuration.
  (
    cd "$runtime_dir"
    exec "$host_binary" -config "$runtime_dir/config.yaml" -local-model
  ) >"$runtime_dir/host.log" 2>&1 &
  active_pid=$!
  if ! wait_for_server "$port"; then
    tail -n 80 "$runtime_dir/host.log" >&2 || true
    return 1
  fi

  plugins_file="$runtime_dir/plugins.json"
  management_call GET "$port" "/v8/management/plugins" >"$plugins_file"
  if ! jq -e '.plugins[] | select(.id == "cpa-key-billing" and .registered == true and .effective_enabled == true)' "$plugins_file" >/dev/null; then
    echo "插件未在 CLIProxyAPI ${host_label} 中注册。" >&2
    tail -n 80 "$runtime_dir/host.log" >&2 || true
    return 1
  fi
  log_step "插件已注册并启用"
  quota_file="$runtime_dir/quota-providers.json"
  quota_filter='.providers[] | select(.plugin_id == "cpa-key-billing" and .supports_reset == true and (.supported_providers | index("codex")))'
  quota_label="标准额度查询与重置能力已注册"
  http_status="$(curl -sS --max-time 30 \
    -H "Authorization: Bearer e2e-management-key" \
    --output "$quota_file" \
    --write-out '%{http_code}' \
    "http://127.0.0.1:$port/v0/management/quota/providers")"
  if [[ "$http_status" == "404" ]]; then
    # v8 has no quota provider list, so hosts without v0 only report the capability per plugin.
    quota_file="$plugins_file"
    quota_filter='.plugins[] | select(.id == "cpa-key-billing" and .supports_quota == true and .quota_provider == "cpa-key-billing")'
    quota_label="标准额度能力已注册（宿主无额度提供方列表，未单独校验重置能力）"
  elif [[ "$http_status" != "200" ]]; then
    echo "读取标准额度能力失败，HTTP ${http_status}。" >&2
    return 1
  fi
  if ! jq -e "$quota_filter" "$quota_file" >/dev/null; then
    echo "插件标准额度能力未注册。" >&2
    return 1
  fi
  log_step "$quota_label"

  assert_headless_price_admission "$port" "$runtime_dir"
  account_call "$port" "/v1/models" >"$runtime_dir/models.json"
  jq -er '.data[].id' "$runtime_dir/models.json" >"$runtime_dir/model-ids.txt"
  while IFS= read -r model_id; do
    jq -n --arg model "$model_id" '{model_id:$model,input_per_1m:1,output_per_1m:2,cache_read_per_1m:0.1,cache_write_per_1m:1.25}' >"$runtime_dir/model-price.json"
    management_call PUT "$port" "/v0/management/plugins/cpa-key-billing/prices" \
      -H "Content-Type: application/json" --data-binary "@$runtime_dir/model-price.json" >"$runtime_dir/price.json"
  done <"$runtime_dir/model-ids.txt"
  log_step "所有测试模型的自定义价已配置"

  prompt="Reply with exactly OK."
  request_index=0
  # Exercise every client/upstream conversion in both modes. Billing must match
  # the dummy upstream's fixed usage buckets; direct responses are checked too.
  provider_cases=(chat responses anthropic gemini)
  matrix_pids=()
  matrix_labels=()
  matrix_clients=()
  matrix_upstreams=()
  matrix_streams=()
  matrix_models=()
  matrix_upstream_models=()
  matrix_responses=()
  matrix_errors=()
  log_step "并发执行 32 个协议转换与 usage 用例"
  for client in chat responses anthropic gemini; do
    client_label="$(protocol_label "$client")"
    for upstream in "${provider_cases[@]}"; do
      upstream_label="$(protocol_label "$upstream")"
      for stream in false true; do
        request_index=$((request_index + 1))
        if [[ "$stream" == "true" ]]; then
          mode="stream"; mode_label="流式"; extension="sse"
        else
          mode="nonstream"; mode_label="非流式"; extension="json"
        fi
        model_id="e2e-${client}-to-${upstream}-${mode}"
        requested_model="$model_id"
        if [[ "$upstream" == "responses" ]]; then
          requested_model="codex/$model_id"
        fi
        billing_model="$requested_model"
        upstream_models="$model_id"
        body="$(request_body "$client" "$requested_model" "$stream" "$prompt")"
        endpoint="$(client_endpoint "$client" "$requested_model" "$stream")"
        printf -v request_number '%02d' "$request_index"
        response_file="$runtime_dir/responses/${request_number}-${client}-to-${upstream}-${mode}.${extension}"
        matrix_labels+=("${client_label} → ${upstream_label} ${mode_label}")
        matrix_clients+=("$client")
        matrix_upstreams+=("$upstream")
        matrix_streams+=("$stream")
        matrix_models+=("$billing_model")
        matrix_upstream_models+=("$upstream_models")
        matrix_responses+=("$response_file")
        matrix_errors+=("$runtime_dir/responses/${request_number}-request.log")
        api_call "$port" "${client_label} → ${upstream_label} ${mode_label}" \
          "$endpoint" "$body" "$client" "$response_file" \
          >"${matrix_errors[$((request_index - 1))]}" 2>&1 &
        matrix_pids+=("$!")
      done
    done
  done

  for ((matrix_index = 0; matrix_index < 32; matrix_index++)); do
    if wait "${matrix_pids[$matrix_index]}"; then
      matrix_request_ok[$matrix_index]=1
    else
      matrix_request_ok[$matrix_index]=0
    fi
  done
  sleep "$usage_settle_seconds"

  request_events_file="$runtime_dir/matrix-billing.json"
  matrix_logs_ok=1
  if ! management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$request_events_file"; then
    matrix_logs_ok=0
  fi

  matrix_failed=0
  for ((matrix_index = 0; matrix_index < 32; matrix_index++)); do
    matrix_ok[$matrix_index]=0
    if [[ "${matrix_request_ok[$matrix_index]}" != "1" ]]; then
      matrix_reasons[$matrix_index]="请求失败"
      matrix_failed=$((matrix_failed + 1))
      continue
    fi
    if (( matrix_logs_ok == 0 )); then
      matrix_reasons[$matrix_index]="日志读取失败"
      matrix_failed=$((matrix_failed + 1))
      continue
    fi

    billing_model="${matrix_models[$matrix_index]}"
    upstream="${matrix_upstreams[$matrix_index]}"
    matches="$(jq -er --arg model "$billing_model" '[.entries[] | select(.billing_model == $model)] | length' "$request_events_file")"
    if [[ "$matches" == "0" ]]; then
      matrix_reasons[$matrix_index]="漏记"
      matrix_failed=$((matrix_failed + 1))
      continue
    fi
    if [[ "$matches" != "1" ]]; then
      matrix_reasons[$matrix_index]="重复 ${matches} 条"
      matrix_failed=$((matrix_failed + 1))
      continue
    fi

    expected_credential="$(provider_credential "$upstream")"
    expected_cache_write="$expected_cache_write_tokens"
    if [[ "$upstream" == "gemini" ]]; then
      expected_cache_write=0
    fi
    expected_uncached=$((expected_input_tokens - expected_cache_read_tokens - expected_cache_write))
    endpoint="$(client_endpoint "${matrix_clients[$matrix_index]}" "$billing_model" "${matrix_streams[$matrix_index]}")"
    # CPA reports Gin's matched route rather than the raw Gemini URL.
    if [[ "${matrix_clients[$matrix_index]}" == "gemini" ]]; then
      endpoint='/v1beta/models/*action'
    fi
    if ! jq -e \
      --arg billing_model "$billing_model" \
      --arg upstream_model "${matrix_upstream_models[$matrix_index]}" \
      --arg endpoint "$endpoint" \
      --arg user_agent "$e2e_user_agent" \
      --arg forwarded_for "$e2e_forwarded_for" \
      --argjson stream "${matrix_streams[$matrix_index]}" \
      --arg credential "$expected_credential" '
        first(.entries[] | select(.billing_model == $billing_model)) |
        .upstream_model == $upstream_model and
        .credential == $credential and
        (.execution.trace_id // "") != "" and
        .execution.generate == true and
        (.execution.selection_id | . == null or test("^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$")) and
        .endpoint == $endpoint and .transport == "http" and
        .user_agent == $user_agent and .x_forwarded_for == $forwarded_for and
        .stream == $stream and
        .failed == false and
        .accounting_quality == "complete" and
        .price_source == "custom" and
        (.latency_ms // 0) > 0 and
        (.ttft_ms // 0) > 0 and
        .ttft_ms <= .latency_ms
      ' "$request_events_file" >/dev/null; then
      matrix_reasons[$matrix_index]="模型、凭证、请求类型或延迟不符"
      matrix_failed=$((matrix_failed + 1))
      continue
    fi
    if ! jq -e \
      --arg billing_model "$billing_model" \
      --argjson uncached "$expected_uncached" \
      --argjson cache_read "$expected_cache_read_tokens" \
      --argjson cache_write "$expected_cache_write" \
      --argjson output "$expected_output_tokens" '
        first(.entries[] | select(.billing_model == $billing_model)).cost |
        .uncached_input_tokens == $uncached and
        .cache_read_tokens == $cache_read and
        .cache_write_tokens == $cache_write and
        .billed_output_tokens == $output and
        .total > 0
      ' "$request_events_file" >/dev/null; then
      matrix_reasons[$matrix_index]="usage 不符"
      matrix_failed=$((matrix_failed + 1))
      continue
    fi

    if [[ "${matrix_clients[$matrix_index]}" == "$upstream" ]]; then
      if ! usage="$(extract_downstream_usage \
        "${matrix_clients[$matrix_index]}" "${matrix_streams[$matrix_index]}" \
        "${matrix_responses[$matrix_index]}" 2>/dev/null)"; then
        matrix_reasons[$matrix_index]="响应 usage 缺失"
        matrix_failed=$((matrix_failed + 1))
        continue
      fi
      IFS=$'\t' read -r input output <<<"$usage"
      if [[ "$input" != "$expected_input_tokens" || "$output" != "$expected_output_tokens" ]]; then
        matrix_reasons[$matrix_index]="响应 usage 不符"
        matrix_failed=$((matrix_failed + 1))
        continue
      fi
    fi
    matrix_ok[$matrix_index]=1
    matrix_reasons[$matrix_index]=""
  done

  for ((matrix_index = 0; matrix_index < 32; matrix_index++)); do
    if [[ "${matrix_ok[$matrix_index]}" == "1" ]]; then
      printf '    [%02d/32] ✓ %s\n' "$((matrix_index + 1))" "${matrix_labels[$matrix_index]}"
    else
      printf '    [%02d/32] ✗ %s（%s）\n' \
        "$((matrix_index + 1))" "${matrix_labels[$matrix_index]}" "${matrix_reasons[$matrix_index]}"
    fi
  done
  if (( matrix_failed != 0 )); then
    printf '  ✗ 协议转换：%d/32 通过，%d/32 失败\n' \
      "$((32 - matrix_failed))" "$matrix_failed"
    return 1
  fi
  log_ok "协议转换：32/32 通过"

  # 名称|客户端|上游|流式|请求模型|计费模型|可能的上游模型
  model_cases=(
    "推理后缀|chat|chat|false|gpt-5.6-sol(high)|gpt-5.6-sol|gpt-5.6-sol"
    "前缀与推理后缀|anthropic|responses|true|codex/gpt-5.6-sol(high)|codex/gpt-5.6-sol|gpt-5.6-sol"
    "模型池|gemini|chat|false|gpt-auto|gpt-auto|gpt-5.6-sol,gpt-5.5"
  )
  log_step "模型路由：推理后缀、前缀与模型池"
  for model_case in "${model_cases[@]}"; do
    IFS='|' read -r case_name client upstream stream requested_model billing_model upstream_models <<<"$model_case"
    client_label="$(protocol_label "$client")"
    upstream_label="$(protocol_label "$upstream")"
    request_index=$((request_index + 1))
    if [[ "$stream" == "true" ]]; then
      mode="stream"; mode_label="流式"; extension="sse"
    else
      mode="nonstream"; mode_label="非流式"; extension="json"
    fi
    body="$(request_body "$client" "$requested_model" "$stream" "$prompt")"
    endpoint="$(client_endpoint "$client" "$requested_model" "$stream")"
    printf -v request_number '%02d' "$request_index"
    response_file="$runtime_dir/responses/${request_number}-${case_name}-${mode}.${extension}"
    request_events_file="$runtime_dir/responses/${request_number}-billing.json"
    api_call "$port" "${case_name}：${client_label} → ${upstream_label} ${mode_label}" \
      "$endpoint" "$body" "$client" "$response_file"
    assert_billing_entry "$port" "$request_index" "$client" "$upstream" \
      "$billing_model" "$upstream_models" "$request_events_file" "$response_file" "$stream"
    actual_upstream_model="$(jq -er '.entries[0].upstream_model' "$request_events_file")"
    printf '    [%d/3] %s：请求 %s；计费 %s；上游 %s\n' \
      "$((request_index - 32))" "$case_name" "$requested_model" "$billing_model" "$actual_upstream_model"
  done

  request_events_file="$runtime_dir/request-events.json"
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/events?limit=100" >"$request_events_file"
  # Four client protocols against four upstream protocols in both modes, plus
  # the three routing cases.
  expected_requests=35
  actual_requests="$(jq -er '.entries | length' "$request_events_file")"
  if [[ "$actual_requests" != "$expected_requests" ]]; then
    echo "CLIProxyAPI ${host_label} 请求事件数量为 ${actual_requests}，预期 ${expected_requests}。" >&2
    return 1
  fi
  account_access_file="$runtime_dir/account-access.json"
  account_prices_file="$runtime_dir/account-prices.json"
  account_events_file="$runtime_dir/account-events.json"
  account_call "$port" "/v0/resource/plugins/cpa-key-billing/profile" >"$account_access_file"
  account_call "$port" "/v0/resource/plugins/cpa-key-billing/subscription" >"$runtime_dir/account-subscription.json"
  account_call "$port" "/v0/resource/plugins/cpa-key-billing/routing" >"$runtime_dir/account-routing.json"
  account_call "$port" "/v0/resource/plugins/cpa-key-billing/prices?model=gpt-5.6-sol" >"$account_prices_file"
  account_call "$port" "/v0/resource/plugins/cpa-key-billing/events?limit=100" >"$account_events_file"
  if ! jq -e '
      .tracked == true and
      has("identity") and (has("subscription") | not) and (has("credentials") | not) and
      (has("keys") | not) and (has("plans") | not) and (has("prices") | not) and
      (has("routing") | not) and (has("bindings") | not)
    ' "$account_access_file" >/dev/null ||
    ! jq -e 'has("subscription") and has("concurrency") and (has("credentials") | not)' "$runtime_dir/account-subscription.json" >/dev/null ||
    ! jq -e '(.models | length) == 0 and (.credentials | length) == 0 and (.warnings | length) == 0' "$runtime_dir/account-routing.json" >/dev/null ||
    ! jq -e 'length > 0 and all(.[]; has("model_id") and has("source") and (has("operation") | not))' \
      "$account_prices_file" >/dev/null ||
    ! jq -e --argjson expected "$expected_requests" '
      .total == $expected and (.entries | length) == $expected and
      all(.entries[]; .scope == "" and (has("auth_index") | not) and has("cost")) and
      all(.entries[].execution // {}; (has("generate") or has("selection_id") or has("measurements")) | not) and
      any(.entries[]; has("executor_type")) and any(.entries[]; has("credential"))
    ' "$account_events_file" >/dev/null; then
    echo "CLIProxyAPI ${host_label} 的 API Key 自助查询范围或响应字段不正确。" >&2
    return 1
  fi
  log_step "API Key 自助查询已验证：仅返回当前 Key 的 35 条请求事件"
  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/analysis" >"$runtime_dir/analysis.json"
  if ! jq -e '
      .usage_distribution.models as $models |
      [$models[] | select((.key | startswith("e2e-")) or (.key | startswith("codex/e2e-")))] as $matrix |
      ($matrix | length) == 32 and
      all($matrix[]; .requests == 1) and
      ([ $models[] | select(.key == "gpt-5.6-sol") | .requests ] | add) == 1 and
      ([ $models[] | select(.key == "codex/gpt-5.6-sol") | .requests ] | add) == 1 and
      ([ $models[] | select(.key == "gpt-auto") | .requests ] | add) == 1
    ' "$runtime_dir/analysis.json" >/dev/null; then
    echo "复杂模型路由的用量统计不正确。" >&2
    return 1
  fi
  log_step "聚合统计已验证：35 条基础计费记录"
  assert_token_detail_billing "$port" "$runtime_dir" "$expected_requests"
  expected_requests=$((expected_requests + 6))
  log_ok "图像、音频 Token 与缓存 TTL：流式、非流式计费已验证"

  log_step "并发限制：SSE 占槽、HTTP 拦截与完成释放"
  assert_concurrency_limit "$port" "$runtime_dir" "$expected_requests"
  expected_requests=$((expected_requests + 1))
  log_step "路由模型规则：无绑定状态、3 次拦截与恢复"
  assert_route_model_policy "$port" "$runtime_dir" "$expected_requests"
  expected_requests=$((expected_requests + 1))
  log_step "路由凭证规则：整类与指定凭证均限制真实候选集"
  assert_route_credential_policy "$port" "$runtime_dir" "$expected_requests"
  expected_requests=$((expected_requests + 2))
  log_step "黑名单：类别排除、单凭证例外、跨规则优先级、全部排除及推理后缀"
  assert_route_blacklist_policy "$port" "$runtime_dir" "$expected_requests"
  expected_requests=$((expected_requests + 2))
  for dimension in amount requests tokens; do
    log_step "订阅额度 ${dimension}：消费、4 种协议拦截与恢复"
    assert_quota_exhausted "$port" "$runtime_dir" "$expected_requests" "$dimension"
    expected_requests=$((expected_requests + 2))
  done

  log_step "共享额度：两个 Key 累计消费、统一拦截、单 Key 重置整个池"
  assert_shared_quota "$port" "$runtime_dir"

  management_call GET "$port" "/v0/management/plugins/cpa-key-billing/plugin-logs" >"$runtime_dir/plugin-logs.json"
  if ! jq -e '[.entries[] | select(.level == "info" and (.message | contains("Loaded billing database")))] | length == 1' \
    "$runtime_dir/plugin-logs.json" >/dev/null; then
    echo "插件日志缺少启动记录：$(jq -c '.entries' "$runtime_dir/plugin-logs.json")" >&2
    return 1
  fi
  log_step "插件启动事件已验证"
  assert_reference_price_billing "$port" "$runtime_dir"
  assert_unpriced_model_policy "$port" "$runtime_dir"
  assert_credential_connection_test "$port" "$runtime_dir"

  kill "$active_pid" >/dev/null 2>&1 || true
  wait "$active_pid" >/dev/null 2>&1 || true
  active_pid=""
  log_ok "${host_label}：61 个上游请求（含 6 个 Token 明细请求、4 个参考价请求、1 个未定价请求和 1 个连接测试），1 次并发拦截，6 次模型拦截，4 次凭证路由，2 次凭证拦截，14 次额度拦截"
}

log_stage "启动 dummy provider"
start_upstream
log_step "监听 127.0.0.1:${upstream_port}"

target_index=0
for target in "${targets[@]}"; do
  run_target "$target" "$target_index"
  target_index=$((target_index + 1))
done

if (( ${#targets[@]} > 1 )); then
  log_ok "全部 ${#targets[@]} 个目标通过"
fi
