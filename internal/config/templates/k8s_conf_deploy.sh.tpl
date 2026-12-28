#!/bin/bash

set -uo pipefail

: "${K8S_DIR:={{ .KubernetesDir }}}"
: "${INIT_PATH:=${K8S_DIR}/init.yaml}"
: "${REGFILE:=${K8S_DIR}/registries.yaml}"
: "${BASE_CONF_NAME:=00-elemental-base-rke2-config.yaml}"

declare -A hosts

{{- range .Nodes }}
hosts[{{ .Hostname }}]={{ .Type }}
{{- end }}

# This is to support both static and DHCP configurations
HOSTNAME=$(</etc/hostname)
[[ -z "${HOSTNAME}" ]] \
  && HOSTNAME=$(</proc/sys/kernel/hostname)

: "${NODETYPE:=${hosts[$HOSTNAME]:-}}"
{{- if .ExternalBootstrap }}
# The image is shared between clusters and carries no node role. Without one there is
# nothing to do yet: the role arrives at boot, in {{ .RuntimeEnvPath }}.
[[ -z "${NODETYPE}" ]] && {
  echo "No node role given in '{{ .RuntimeEnvPath }}': not installing RKE2"
  exit 0
}
{{- else }}
[[ -z "${NODETYPE}" ]] && {
  echo "Error: Undeclared 'NODETYPE' for hostname '${HOSTNAME}'" >&2
  exit 1
}
{{- end }}

is_init_node=false
{{- if .InitNode.Hostname }}
[[ "${HOSTNAME}" == "{{ .InitNode.Hostname }}" ]] && is_init_node=true
{{- end }}

: "${IS_INIT_NODE:=${is_init_node}}"
CONFIGFILE="${K8S_DIR}/${NODETYPE}.yaml"
[[ "${IS_INIT_NODE}" == "true" ]] && CONFIGFILE="${INIT_PATH}"

RKE2_CFG_DROP_IN_PATH="/etc/rancher/rke2/config.yaml.d"
mkdir -p "${RKE2_CFG_DROP_IN_PATH}"
cp "${CONFIGFILE}" "${RKE2_CFG_DROP_IN_PATH}/${BASE_CONF_NAME}"

# The registries file of the image and the one of the cluster.
#
# The image can carry one (the registry that serves the images embedded in it, a registry that only speaks plain
# HTTP). Whoever creates a cluster can hand the node another before this script runs: a bootstrap provider writes
# ${RKE2_REGFILE}, and some write ${REGFILE} too because that used to be the only file that survived. Neither
# replaces the other: they are merged, the image's mirrors first for a registry both name. ${IMAGE_REGFILE} is the
# image's file under a name nobody else writes to; an image built before it existed has only ${REGFILE}.
: "${IMAGE_REGFILE:=${K8S_DIR}/registries.image.yaml}"
: "${RKE2_REGFILE:=/etc/rancher/rke2/registries.yaml}"
: "${ELEMENTAL3CTL:=elemental3ctl}"

image_regfile="${IMAGE_REGFILE}"
[[ -e "${image_regfile}" ]] || image_regfile="${REGFILE}"

if [[ -e "${image_regfile}" ]]; then
  cluster_regfile=""
  if [[ -s "${RKE2_REGFILE}" ]] && ! cmp -s "${image_regfile}" "${RKE2_REGFILE}"; then
    cluster_regfile="${RKE2_REGFILE}"
  elif [[ -s "${REGFILE}" ]] && ! cmp -s "${image_regfile}" "${REGFILE}"; then
    cluster_regfile="${REGFILE}"
  fi

  if [[ -z "${cluster_regfile}" ]]; then
    install -D -m 0600 "${image_regfile}" "${RKE2_REGFILE}"
  elif "${ELEMENTAL3CTL}" merge-registries --image "${image_regfile}" --cluster "${cluster_regfile}" --output "${RKE2_REGFILE}"; then
    echo "Registries of the image and of the cluster merged into ${RKE2_REGFILE}"
  else
    # Not a reason to leave the node without Kubernetes, e.g. an operating system whose elemental3ctl does not
    # know the command yet. Then exactly what this script did before it merged: ${REGFILE} is installed, which is
    # the image's file unless the cluster's creator replaced it (the image no longer writes ${REGFILE} itself).
    fallback_regfile="${REGFILE}"
    [[ -e "${fallback_regfile}" ]] || fallback_regfile="${image_regfile}"
    echo "Warning: the registries of the image could not be merged with '${cluster_regfile}'; '${fallback_regfile}' is used, as before" >&2
    install -D -m 0600 "${fallback_regfile}" "${RKE2_REGFILE}"
  fi
fi

{{- if and .APIVIP4 .APIHost }}
grep -q "{{ .APIVIP4 }} {{ .APIHost }}" /etc/hosts \
  || echo "{{ .APIVIP4 }} {{ .APIHost }}" >> /etc/hosts
{{- end }}

{{- if and .APIVIP6 .APIHost }}
grep -q "{{ .APIVIP6 }} {{ .APIHost }}" /etc/hosts \
  || echo "{{ .APIVIP6 }} {{ .APIHost }}" >> /etc/hosts
{{- end }}

echo "Installing RKE2 from embedded artifacts..."

export INSTALL_RKE2_ARTIFACT_PATH="{{ .InstallPath }}"
export INSTALL_RKE2_TAR_PREFIX={{ .RKE2Prefix }}

if ! sh "{{ .InstallScript }}"; then
  echo "Error: RKE2 installation failed" >&2
  exit 1
fi

{{- if .ExternalBootstrap }}

# A bootstrap provider that calls {{ .BootstrapHook }} enables and starts RKE2 itself.
[[ "${START_RKE2:-true}" == "true" ]] || exit 0
{{- end }}

systemctl enable --now "rke2-${NODETYPE}.service"
