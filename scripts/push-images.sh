#!/usr/bin/env bash
# Builds the arm64 Lambda images, pushes them to the central ECR with unique
# tags and writes their digests to images.auto.tfvars.json of the target
# environment, so Terraform deploys exactly these images.
#
# Usage: scripts/push-images.sh <ecr-env-dir> <target-env-dir>
# AWS credentials in the environment must be those of the ECR account.
set -euo pipefail

ECR_DIR="${1:?usage: push-images.sh <ecr-env-dir> <target-env-dir>}"
ENV_DIR="${2:?usage: push-images.sh <ecr-env-dir> <target-env-dir>}"
APPS=(avaliador executor consulta)

REPO=$(terraform -chdir="$ECR_DIR" output -raw ecr_repository_url)
REGISTRY="${REPO%%/*}"
REGION=$(echo "$REGISTRY" | cut -d. -f4)
TAG_SUFFIX=$(date -u +%Y%m%dT%H%M%S)

aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$REGISTRY" >/dev/null

declare -A DIGESTS
for app in "${APPS[@]}"; do
  tag="$app-$TAG_SUFFIX"
  docker build --platform linux/arm64 --provenance=false --build-arg APP="$app" -t "$REPO:$tag" . >/dev/null
  docker push "$REPO:$tag" >/dev/null
  digest=$(aws ecr describe-images --region "$REGION" --repository-name "${REPO#*/}" \
    --image-ids imageTag="$tag" --query 'imageDetails[0].imageDigest' --output text)
  DIGESTS[$app]="$REPO@$digest"
  echo "pushed $tag -> $digest"
done

jq -n --arg a "${DIGESTS[avaliador]}" --arg e "${DIGESTS[executor]}" --arg c "${DIGESTS[consulta]}" \
  '{images: {avaliador: $a, executor: $e, consulta: $c}}' > "$ENV_DIR/images.auto.tfvars.json"
echo "wrote $ENV_DIR/images.auto.tfvars.json"
