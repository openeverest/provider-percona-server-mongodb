# Helpers for the storage retention tests. The caller sets NAME (the Instance),
# POD and CONTAINER (where mongosh runs) and URI (without credentials).
set -e

k() { kubectl -n "$NAMESPACE" "$@"; }

secret_value() {
  k get secret "everest-secrets-$NAME" -o jsonpath="{.data.$1}" | base64 -d
}

mongo() {
  k exec "$POD" -c "$CONTAINER" -- mongosh --quiet "$URI" \
    -u "$(secret_value MONGODB_DATABASE_ADMIN_USER)" \
    -p "$(secret_value MONGODB_DATABASE_ADMIN_PASSWORD)" \
    --authenticationDatabase admin --eval "$1"
}

# retry <attempts> <command...>, 5s apart.
retry() {
  attempts=$1
  shift
  for _ in $(seq 1 "$attempts"); do
    "$@" && return 0
    sleep 5
  done
  echo "gave up on: $*"
  return 1
}

# Data volumes of the Instance as name=uid, so a re-created volume is noticed.
volumes() {
  k get pvc -l "app.kubernetes.io/instance=$NAME" \
    -o jsonpath='{range .items[*]}{.metadata.name}={.metadata.uid}{"\n"}{end}' | sort
}

deletes_volumes() {
  k get psmdb "$NAME" -o jsonpath='{.metadata.finalizers}' | grep -q percona.com/delete-psmdb-pvc
}

gone() {
  [ -z "$(k get "$@" --ignore-not-found -o name)" ]
}

# The Instance goes away before its cluster does, so wait for both.
delete_instance() {
  k delete instance "$NAME" --wait=true --timeout=8m
  retry 96 gone psmdb "$NAME"
  retry 60 gone pods -l "app.kubernetes.io/instance=$NAME"
}

write_marker() {
  mongo 'db.getSiblingDB("retention").markers.insertOne({_id: 1, value: "kept"}, {writeConcern: {w: "majority"}})'
}

has_marker() {
  [ "$(mongo 'db.getSiblingDB("retention").markers.findOne({_id: 1})?.value')" = kept ]
}

# Writes data and remembers what a re-created Instance must find again.
remember() {
  if deletes_volumes; then
    echo "a Retain cluster must not be set to delete volumes"
    return 1
  fi
  retry 24 write_marker
  volumes >volumes.before
  test "$(wc -l <volumes.before)" -eq "$1"
  k create configmap "$NAME-before" \
    --from-file=volumes=volumes.before \
    --from-literal=password="$(secret_value MONGODB_DATABASE_ADMIN_PASSWORD)"
  rm volumes.before
}

# Volumes and the Secrets needed to read them must be the ones remembered.
check_retained() {
  test "$(volumes)" = "$(k get configmap "$NAME-before" -o jsonpath='{.data.volumes}')"
  test "$(secret_value MONGODB_DATABASE_ADMIN_PASSWORD)" = "$(k get configmap "$NAME-before" -o jsonpath='{.data.password}')"
  k get secret "internal-$NAME-users" "$NAME-mongodb-encryption-key" -o name
}
