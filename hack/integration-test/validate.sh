#!/bin/bash

set -ex

dir=$(dirname "$0")
ici=imageclusterinstalls.extensions.hive.openshift.io

# Print the HTTP status the image server returns for a URL. The server is only reachable
# from inside the cluster, so run curl in its own container. A failed request must not end the
# script, the callers check the status.
http_status() {
  oc exec -n image-based-install-operator deploy/image-based-install-operator -c server -- \
    curl -sk -m 20 -o /dev/null -w '%{http_code}' --connect-to ::localhost:8000 "$1" || true
}

dataimage_state() {
  oc get -n ibi-test dataimage ostest-extraworker -ojsonpath='{.metadata.uid} {.metadata.deletionTimestamp} {.spec.url}'
}

echo "Waiting for configuration ISO URL to be set on ImageClusterInstall ibi-test/ibi-test"

for i in {1..120}; do
  url=$(oc get -n ibi-test dataimage ostest-extraworker -ojsonpath='{.spec.url}' || true)
  if [[ -n "$url" ]]; then
    break
  fi
  sleep 1
done

if [[ -z "$url" ]]; then
  echo "ERROR: configurationImageURL on ImageClusterInstall ibi-test/ibi-test was not set within 120 seconds"
  exit 1
fi

echo "Checking that the configuration ISO is only served with its token"
uid=$(oc get -n ibi-test $ici ibi-test -ojsonpath='{.metadata.uid}')
tokenless_url="${url%/images/*}/images/ibi-test/$uid.iso"
wrong_token_url="${url%/images/*}/images/ibi-test/$uid/$(printf '0%.0s' {1..64}).iso"

status=$(http_status "$url")
if [[ "$status" != 200 ]]; then
  echo "ERROR - The configuration ISO URL returned $status instead of 200"
  exit 1
fi
for bad_url in "$tokenless_url" "$wrong_token_url"; do
  status=$(http_status "$bad_url")
  if [[ "$status" != 404 ]]; then
    echo "ERROR - $bad_url returned $status instead of 404"
    exit 1
  fi
done

echo "Checking that a user who cannot update the BareMetalHost cannot reference it"
if res=$(oc create --as ibi-test-tenant -f "$dir/tenant-imageclusterinstall.yaml" 2>&1); then
  echo "ERROR - ImageClusterInstall was accepted from a user who cannot update the BareMetalHost"
  exit 1
fi
if ! echo "$res" | grep "cannot update BareMetalHost ibi-test/ostest-extraworker"; then
  echo "ERROR - ImageClusterInstall was refused for another reason: $res"
  exit 1
fi

echo "Checking that the same user is accepted once allowed to update the BareMetalHost"
dataimage_before=$(dataimage_state)
oc create role -n ibi-test bmh-updater --verb=update --resource=baremetalhosts.metal3.io --resource-name=ostest-extraworker
oc create rolebinding -n ibi-test bmh-updater --role=bmh-updater --user=ibi-test-tenant

# The new role can take a moment to be seen by every API server
created=""
for i in {1..30}; do
  if oc create --as ibi-test-tenant -f "$dir/tenant-imageclusterinstall.yaml"; then
    created=true
    break
  fi
  sleep 1
done
if [[ -z "$created" ]]; then
  echo "ERROR - ImageClusterInstall was refused from a user who can update the BareMetalHost"
  exit 1
fi

echo "Checking that the second ImageClusterInstall leaves the first one's DataImage alone"
for i in {1..60}; do
  message=$(oc get -n ibi-test-tenant $ici ibi-test-tenant -ojsonpath='{.status.conditions[?(@.type=="RequirementsMet")].message}' || true)
  if [[ "$message" == *"already used by ImageClusterInstall ibi-test/ibi-test"* ]]; then
    break
  fi
  sleep 1
done
if [[ "$message" != *"already used by ImageClusterInstall ibi-test/ibi-test"* ]]; then
  echo "ERROR - The second ImageClusterInstall does not report that the host is in use: $message"
  exit 1
fi

# The operator handles the DataImage before it lets the ImageClusterInstall go
delete_failed=""
oc delete -n ibi-test-tenant $ici ibi-test-tenant --timeout=60s || delete_failed=true
dataimage_after=$(dataimage_state || true)
if [[ -n "$delete_failed" || "$dataimage_after" != "$dataimage_before" ]]; then
  echo "ERROR - Deleting the second ImageClusterInstall failed or changed the DataImage from '$dataimage_before' to '$dataimage_after'"
  exit 1
fi

echo "Checking that a started installation with a token-less URL gets a token after an operator restart"
# There is no baremetal-operator, so report the host as provisioned to get the installation started
oc patch -n ibi-test baremetalhost ostest-extraworker --subresource=status --type=merge -p \
  '{"status":{"provisioning":{"state":"externally provisioned","ID":"","image":{"url":""}},"operationalStatus":"OK","poweredOn":false,"errorMessage":"","errorCount":0,"hardwareProfile":"unknown","operationHistory":{}}}'
oc wait -n ibi-test $ici ibi-test --for=condition=RequirementsMet --timeout=60s

# Make the DataImage look like one from a version without tokens. The token file and the ISO
# are in an emptyDir, so they go away with the pod, like in an upgrade.
oc annotate -n ibi-test dataimage ostest-extraworker imageclusterinstall.extensions.hive.openshift.io/owner-
oc patch -n ibi-test dataimage ostest-extraworker --type=merge -p "{\"spec\":{\"url\":\"$tokenless_url\"}}"
oc delete pod -n image-based-install-operator -l app=image-based-install-operator
"$dir/wait-for-ready.sh"

# The new pod only starts to reconcile when the leader lease of the old one expires
for i in {1..120}; do
  url=$(oc get -n ibi-test dataimage ostest-extraworker -ojsonpath='{.spec.url}' || true)
  if [[ "$url" == "${tokenless_url%.iso}/"*.iso ]]; then
    break
  fi
  sleep 1
done
if [[ "$url" != "${tokenless_url%.iso}/"*.iso ]]; then
  echo "ERROR - The DataImage URL has no token 120 seconds after the operator restart: $url"
  exit 1
fi

# The token file is written right after the URL is updated
for i in {1..10}; do
  status=$(http_status "$url")
  if [[ "$status" == 200 ]]; then
    break
  fi
  sleep 1
done
if [[ "$status" != 200 ]]; then
  echo "ERROR - The updated configuration ISO URL returned $status instead of 200"
  exit 1
fi

echo "Waiting for deleting data image after deletion of ici"
oc get -n ibi-test dataimage ostest-extraworker
oc delete $ici -n ibi-test ibi-test --wait=false

for i in {1..30}; do
  if oc get -n ibi-test dataimage ostest-extraworker 2>&1 | grep NotFound; then
    echo "DataImage was removed successfully"
    exit 0
  fi
  echo "Found existing DataImage, waiting for delete ($i)..."
  sleep 1
done

echo "ERROR - Failed to remove DataImage on ICI deletion"
exit 1
