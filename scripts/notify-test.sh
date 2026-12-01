#!/usr/bin/env bash
# Posts a sample notification card to the Power Automate / Teams webhook, in
# the same format the Lambdas send (internal/notify). Use it to check the flow
# before deploying the URL.
#
# Usage: scripts/notify-test.sh '<webhook url>' [card|message]
#    or: NOTIFY_WEBHOOK_URL='<webhook url>' scripts/notify-test.sh
# card (default) posts the Adaptive Card itself; message wraps it in
# message/attachments (Teams "webhook request" workflow template).
set -euo pipefail

URL="${1:-${NOTIFY_WEBHOOK_URL:?usage: notify-test.sh <webhook url> [card|message]}}"
FORMAT="${2:-${NOTIFY_FORMAT:-card}}"

card=$(cat <<'JSON'
{
  "$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
  "type": "AdaptiveCard",
  "version": "1.4",
  "msteams": {"width": "Full"},
  "body": [
    {"type": "TextBlock", "text": "RDS Scale up: rds-exemplo concluído (TESTE)", "weight": "Bolder", "size": "Medium", "color": "Good", "wrap": true},
    {"type": "TextBlock", "text": "Mensagem de teste do rds-scheduler. Nenhum banco foi alterado.", "wrap": true},
    {"type": "FactSet", "facts": [
      {"title": "Instância", "value": "rds-exemplo"},
      {"title": "Classe", "value": "db.t3.small → db.t3.medium"},
      {"title": "Conta / região", "value": "000000000000 / us-east-1"},
      {"title": "Motivo", "value": "CPU >= 85% por 20 minutos"},
      {"title": "Duração", "value": "15m"}
    ]}
  ]
}
JSON
)

case "$FORMAT" in
  card) payload="$card" ;;
  message) payload=$(jq -n --argjson c "$card" '{type: "message", attachments: [{contentType: "application/vnd.microsoft.card.adaptive", contentUrl: null, content: $c}]}') ;;
  *) echo "format must be card or message" >&2; exit 2 ;;
esac

# Never print the URL: it carries the flow signature.
code=$(curl -sS -o /dev/stderr -w '%{http_code}' -X POST -H 'Content-Type: application/json' --data "$payload" "$URL")
echo
if [[ "$code" == 2* ]]; then
  echo "OK (HTTP $code): check the Teams channel."
else
  echo "FAILED (HTTP $code)" >&2
  exit 1
fi
