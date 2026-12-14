# Copyright 2022 Google Inc.

%include %build_rpm_options

Summary: "Google Cloud Agent for SAP."
Group: Application
License: ASL 2.0
Vendor: Google, Inc.
Provides: google-cloud-sap-agent
Obsoletes: google-sapnetweavermonitoring-agent

%description
"Google Cloud Agent for SAP."

%define _confdir /etc/%{name}
%define _bindir /usr/bin
%define _docdir /usr/share/doc/%{name}
%define _servicedir /usr/share/%{name}/service

%install
# clean away any previous RPM build root
/bin/rm --force --recursive "${RPM_BUILD_ROOT}"

%include %build_rpm_install

%files
%defattr(-,root,root)
%attr(755,root,root) %{_bindir}/google_cloud_sap_agent
%config(noreplace) %attr(0600,root,root) %{_confdir}/configuration.json
%attr(0644,root,root) %{_servicedir}/%{name}.service
%attr(0644,root,root) %{_docdir}/LICENSE
%attr(0644,root,root) %{_docdir}/README.md
%attr(0644,root,root) %{_docdir}/THIRD_PARTY_NOTICES

%pre
# If we need to check install / upgrade ($1 = 1 is install, $1 = 2 is upgrade)

# SAP Agent
# if the agent is running - stop it
if `systemctl is-active --quiet %{name} > /dev/null 2>&1`; then
    systemctl stop %{name}
fi

# v2 NetWeaver agent detection - stop it if it is running
if `systemctl is-active --quiet google-sapnetweavermonitoring-agent > /dev/null 2>&1`; then
    systemctl stop google-sapnetweavermonitoring-agent
    systemctl disable google-sapnetweavermonitoring-agent
fi

# v1 NetWeaver agent detection - stop it if it is running and disable the cron(s)
if [[ -d /opt/gcpmetricsprovider ]]; then
  # remove crontab entries if they exist
  crontab -l | grep -v "/opt/gcpmetricsprovider/monitor.sh" | crontab -
  crontab -l | grep -v "/opt/gcpmetricsprovider/update.sh" | crontab -
  # kill the old agent if it is running
  kill $(ps aux | grep '[g]cpmetricsprovider.jar' | head -n1 | awk '{print $2}')
  # remove the old agent
  rm -fr /opt/gcpmetricsprovider
fi


%post

# Run legacy v2 NetWeaver and HANA Monitoring Agent migrations only on fresh install ($1 == 1),
# and only when the source directories and configuration files are root-owned, not group/world
# writable, and not symlinks.
is_safe_root_dir() {
  [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u' "$1")" = "0" ] && case "$(stat -c '%A' "$1")" in ?????-??-?) true ;; *) false ;; esac
}
is_safe_root_file() {
  [ -f "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u' "$1")" = "0" ] && case "$(stat -c '%A' "$1")" in ?????-??-?) true ;; *) false ;; esac
}
extract_yaml_value() {
  awk -v k="$1" '
    $0 ~ "^[[:space:]]*" k "[[:space:]]*:" {
      sub("^[[:space:]]*" k "[[:space:]]*:[[:space:]]*", "")
      sub(/[[:space:]]*(#.*)?$/, "")
      print
      exit
    }
  ' "$2" | tr -d "\"'\r"
}

if [ "${1:-0}" -eq 1 ]; then
  # v2 NetWeaver agent migrate configuration and remove
  V2_DIR="/usr/sap/google-sapnetweavermonitoring-agent"
  V2_CONF_DIR="${V2_DIR}/conf"
  V2_CONF="${V2_CONF_DIR}/configuration.yaml"
  if is_safe_root_dir "${V2_DIR}"; then
    # migrate
    if is_safe_root_dir "${V2_CONF_DIR}" && is_safe_root_file "${V2_CONF}"; then
      # create the config that we will append to
      CONFIG="{"$'\n'
      CONFIG="${CONFIG}  \"provide_sap_host_agent_metrics\": true,"$'\n'
      CONFIG="${CONFIG}  \"log_level\": \"INFO\","$'\n'
      # bare_metal
      BARE_METAL=$(extract_yaml_value "bare_metal" "${V2_CONF}")
      if [ "${BARE_METAL}" = "true" ]; then
        CONFIG="${CONFIG}  \"bare_metal\": true,"$'\n'
      fi

      # collect_workload_metrics
      CONFIG="${CONFIG}  \"collection_configuration\": {"$'\n'
      WLM=$(extract_yaml_value "collect_workload_metrics" "${V2_CONF}")
      if [ "${WLM}" = "true" ]; then
        CONFIG="${CONFIG}    \"collect_workload_validation_metrics\": true,"$'\n'
      else
        CONFIG="${CONFIG}    \"collect_workload_validation_metrics\": false,"$'\n'
      fi
      CONFIG="${CONFIG}    \"collect_process_metrics\": false"$'\n'"  }"

      # project_id, zone, instance_id (strictly validated before JSON interpolation)
      PROJECT_ID=$(extract_yaml_value "project_id" "${V2_CONF}")
      ZONE=$(extract_yaml_value "zone" "${V2_CONF}")
      INSTANCE_ID=$(extract_yaml_value "instance_id" "${V2_CONF}")
      printf '%s\n' "${PROJECT_ID}" | grep -Eq '^[a-zA-Z0-9._:-]+$' || PROJECT_ID=""
      printf '%s\n' "${ZONE}" | grep -Eq '^[a-zA-Z0-9-]+$' || ZONE=""
      printf '%s\n' "${INSTANCE_ID}" | grep -Eq '^[a-zA-Z0-9-]+$' || INSTANCE_ID=""
      if [ "${PROJECT_ID}" != "" ] || [ "${ZONE}" != "" ] || [ "${INSTANCE_ID}" != "" ]; then
        CONFIG="${CONFIG},"$'\n'"  \"cloud_properties\": {"
        COMMA="false"
        if [ "${PROJECT_ID}" != "" ]; then
          CONFIG="${CONFIG}"$'\n'"    \"project_id\": \"${PROJECT_ID}\""
          COMMA="true"
        fi
        if [ "${ZONE}" != "" ]; then
          if [ "${COMMA}" = "true" ]; then
            CONFIG="${CONFIG},"
          fi
          CONFIG="${CONFIG}"$'\n'"    \"zone\": \"${ZONE}\""
          COMMA="true"
        fi
        if [ "${INSTANCE_ID}" != "" ]; then
          if [ "${COMMA}" = "true" ]; then
            CONFIG="${CONFIG},"
          fi
          CONFIG="${CONFIG}"$'\n'"    \"instance_id\": \"${INSTANCE_ID}\""
        fi
        CONFIG="${CONFIG}"$'\n'"  }"
      fi
      # finally close off the config
      CONFIG="${CONFIG}"$'\n'"}"
      # atomically move the migrated configuration into place with restricted permissions
      if [ ! -L "%{_confdir}/configuration.json" ]; then
        TMP_CFG=$(mktemp "%{_confdir}/.configuration.json.XXXXXX")
        if [ -n "${TMP_CFG}" ]; then
          chmod 0600 "${TMP_CFG}"
          chown root:root "${TMP_CFG}"
          printf '%s\n' "${CONFIG}" > "${TMP_CFG}"
          mv -f "${TMP_CFG}" "%{_confdir}/configuration.json"
        fi
      fi
    fi
    # remove the v2 agent logs
    rm -fr /var/log/google-sapnetweavermonitoring-agent*  > /dev/null 2>&1
  fi

  # migrate HANA Monitoring Agent and remove its contents
  HMA_DIR="/usr/sap/google-saphanamonitoring-agent"
  HMA_CONF_DIR="${HMA_DIR}/conf"
  HMA_CONF="${HMA_CONF_DIR}/configuration.yaml"
  if is_safe_root_dir "${HMA_DIR}" && is_safe_root_dir "${HMA_CONF_DIR}" && is_safe_root_file "${HMA_CONF}"; then
    # invoking the migration flow
    timeout 30 %{_bindir}/google_cloud_sap_agent migratehma;
    if [ $? -eq 0 ]; then
      if [ ! -L "%{_confdir}/backup-of-hanamonitoring-configuration.yaml" ]; then
        install -m 0600 -o root -g root "${HMA_CONF}" "%{_confdir}/backup-of-hanamonitoring-configuration.yaml"
      fi
      # migration successful, uninstall HANA Monitoring Agent and remove unwanted files
      # TODO: Explore how to remove the package in case of successful migration only.
      if `type "systemctl" > /dev/null 2>&1 && systemctl is-active --quiet google-saphanamonitoring-agent`; then
        systemctl stop google-saphanamonitoring-agent
      fi
      # if the agent is enabled - disable it
      if `type "systemctl" > /dev/null 2>&1 && systemctl is-enabled --quiet google-saphanamonitoring-agent`; then
        systemctl disable google-saphanamonitoring-agent
      fi
      # init.d based (RHEL 6) check
      if [ ! -d "/usr/lib/systemd/system/" ] && [ ! -d "/lib/systemd/system/" ] && [ -d "/etc/init.d" ]; then
        chkconfig --del google-saphanamonitoring-agent
        service google-saphanamonitoring-agent stop
      fi
      rm -f /lib/systemd/system/google-saphanamonitoring-agent.service
      rm -f /usr/lib/systemd/system/google-saphanamonitoring-agent.service
      rm -fr /usr/sap/google-saphanamonitoring-agent
      # if it's an init.d system
      rm -f /etc/init.d/google-saphanamonitoring-agent
      # remove the HANA Monitoring Agent logs
      rm -fr /var/log/google-saphanamonitoring-agent*  > /dev/null 2>&1
    fi
  fi
fi

# Enforce 0600 root:root on configuration, backup, and maintenance files across fresh installs and upgrades.
for cfg in "%{_confdir}/configuration.json" "%{_confdir}/configuration.json.bak" "%{_confdir}/backup-of-hanamonitoring-configuration.yaml" "%{_confdir}/maintenance.json"; do
  if [ -f "${cfg}" ] && [ ! -L "${cfg}" ]; then
    chown root:root "${cfg}"
    chmod 0600 "${cfg}"
  fi
done

# link the systemd service and reload the daemon
# RHEL
if [ -d "/lib/systemd/system/" ]; then
    cp -f %{_servicedir}/%{name}.service /lib/systemd/system/%{name}.service
    systemctl daemon-reload
fi
# SLES
if [ -d "/usr/lib/systemd/system/" ]; then
    cp -f %{_servicedir}/%{name}.service /usr/lib/systemd/system/%{name}.service
    systemctl daemon-reload
fi

# enable and start the agent
systemctl enable %{name}
systemctl start %{name}

# log usage metrics for install
timeout 30 %{_bindir}/google_cloud_sap_agent logusage -s INSTALLED &> /dev/null || true

# next steps instructions
echo ""
echo "##########################################################################"
echo "Google Cloud Agent for SAP has been installed"
echo ""
echo "You can view the logs in /var/log/%{name}.log"
echo ""
echo "Verify the agent is running with: "
echo  "    sudo systemctl status %{name}"
echo "Verify the agents SAP Host Agent metrics with: "
echo "    curl localhost:18181"
echo "Configuration is available in %{_confdir}/configuration.json"
echo ""
echo "Documentation can be found at https://cloud.google.com/solutions/sap"
echo "##########################################################################"
echo ""

%preun
# $1 == 0 is uninstall, $1 == 1 is upgrade
if [ "$1" = "0" ]; then
  # Uninstall
  # if the agent is running - stop it
  if `type "systemctl" > /dev/null 2>&1 && systemctl is-active --quiet %{name}`; then
      systemctl stop %{name}
  fi
  # if the agent is enabled - disable it
  if `type "systemctl" > /dev/null 2>&1 && systemctl is-enabled --quiet %{name}`; then
      systemctl disable %{name}
  fi
  # log usage metrics for uninstall
  timeout 30 %{_bindir}/google_cloud_sap_agent logusage -s UNINSTALLED &> /dev/null || true
fi

%postun
# $1 == 0 is uninstall, $1 == 1 is upgrade
if [ "$1" = "0" ]; then
  # Uninstall
  rm -f /lib/systemd/system/%{name}.service
  rm -f /usr/lib/systemd/system/%{name}.service
  rm -fr %{_docdir}
  rm -fr %{_confdir}
else
  # log usage metrics for upgrade
  timeout 30 %{_bindir}/google_cloud_sap_agent logusage -s UPDATED -pv "%{name}-%{VERSION}-%{RELEASE}" &> /dev/null || true
fi
