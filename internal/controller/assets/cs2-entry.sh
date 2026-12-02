#!/bin/bash
# Upstream: https://github.com/joedwards32/CS2/blob/main/steamrt4/etc/entry.sh (+ CS2_SKIP_UPDATE guard, see below)
# Owned by Spawnpoint (spec §9): embedded into the controller, which keeps it in the ConfigMap
# spawnpoint-cs2-entry and mounts it over /home/steam/entry.sh of the cs2 container. Keep it in
# step with the pinned joedwards32/cs2 image (DefaultCS2Image) when that digest changes.
# Spawnpoint patch: CS2_SKIP_UPDATE (game files come from a snapshot clone), SPAWNPOINT_SHARED_DIR
# (RCON password, GSLT and public IP from the shared dir of fleet pods), net_public_adr.

# Debug

## Steamcmd debugging
if [[ $DEBUG -eq 1 ]] || [[ $DEBUG -eq 3 ]]; then
    STEAMCMD_SPEW="+set_spew_level 4 4"
fi
## CS2 server debugging
if [[ $DEBUG -eq 2 ]] || [[ $DEBUG -eq 3 ]]; then
    CS2_LOG="on"
    CS2_LOG_FILE=1
    CS2_LOG_MONEY=1
    CS2_LOG_DETAIL=3
    CS2_LOG_ITEMS=1
fi

## Spawnpoint patch: Spawnpoint fleet pods (spec §9). The rcon-init container wrote the RCON password and
## the sidecar writes the public IP of the GameServer's LoadBalancer Service into the shared dir.
## Read the password before server.cfg is rendered and wait for the IP so net_public_adr is right.
if [[ -n "${SPAWNPOINT_SHARED_DIR}" ]]; then
    if [[ -s "${SPAWNPOINT_SHARED_DIR}/rcon_password" ]]; then
        CS2_RCONPW="$(< "${SPAWNPOINT_SHARED_DIR}/rcon_password")"
    fi
    ## The token-claim init container wrote the GSLT of this server (spec §9). pre.sh and the
    ## server arguments below pick it up as SRCDS_TOKEN. Never echo it.
    if [[ -s "${SPAWNPOINT_SHARED_DIR}/srcds_token" ]]; then
        SRCDS_TOKEN="$(< "${SPAWNPOINT_SHARED_DIR}/srcds_token")"
        export SRCDS_TOKEN
    elif [[ "${SPAWNPOINT_STEAM_TOKEN:-}" == "required" ]]; then
        echo "No Steam game server login token in ${SPAWNPOINT_SHARED_DIR}/srcds_token, refusing to start" >&2
        exit 1
    fi
    waited=0
    until [[ -s "${SPAWNPOINT_SHARED_DIR}/public_ip" ]]; do
        if (( waited % 30 == 0 )); then
            echo "Waiting for the public IP in ${SPAWNPOINT_SHARED_DIR}/public_ip (${waited}s)"
        fi
        sleep 1
        waited=$((waited + 1))
    done
fi
SPAWNPOINT_PUBLIC_IP_FILE="${SPAWNPOINT_SHARED_DIR:-/shared}/public_ip"

# Create App Dir
mkdir -p "${STEAMAPPDIR}" || true

# Download Updates
if [[ "$STEAMAPPVALIDATE" -eq 1 ]]; then
    VALIDATE="validate"
else
    VALIDATE=""
fi

## Spawnpoint patch: game files come from a snapshot clone, do not run steamcmd per pod.
if [[ "${CS2_SKIP_UPDATE:-0}" == "1" ]]; then
    echo "CS2_SKIP_UPDATE=1: skipping steamcmd app_update"
else
    ## SteamCMD can fail to download
    ## Retry logic
    MAX_ATTEMPTS=3
    attempt=0
    while [[ $steamcmd_rc != 0 ]] && [[ $attempt -lt $MAX_ATTEMPTS ]]; do
        ((attempt+=1))
        if [[ $attempt -gt 1 ]]; then
            echo "Retrying SteamCMD, attempt ${attempt}"
            # Stale appmanifest data can lead for HTTP 401 errors when requesting old
            # files from SteamPipe CDN
            echo "Removing steamapps (appmanifest data)..."
            rm -rf "${STEAMAPPDIR}/steamapps"
        fi
        eval bash "${STEAMCMDDIR}/steamcmd.sh" "${STEAMCMD_SPEW}"\
                                    +force_install_dir "${STEAMAPPDIR}" \
                                    +@bClientTryRequestManifestWithoutCode 1 \
    				+login anonymous \
    				+app_update "${STEAMAPPID}" -beta "${STEAMAPPVERSION}" "${VALIDATE}"\
    				+quit
        steamcmd_rc=$?
    done

    ## Exit if steamcmd fails
    if [[ $steamcmd_rc != 0 ]]; then
        exit $steamcmd_rc
    fi
fi

# FIX: steamclient.so fix
mkdir -p ~/.steam/sdk64
ln -sfT ${STEAMCMDDIR}/linux64/steamclient.so ~/.steam/sdk64/steamclient.so

# Install server.cfg
mkdir -p $STEAMAPPDIR/game/csgo/cfg
cp /etc/server.cfg "${STEAMAPPDIR}"/game/csgo/cfg/server.cfg

# Install hooks if they don't already exist
if [[ ! -f "${STEAMAPPDIR}/pre.sh" ]] ; then
    cp /etc/pre.sh "${STEAMAPPDIR}/pre.sh"
fi
if [[ ! -f "${STEAMAPPDIR}/post.sh" ]] ; then
    cp /etc/post.sh "${STEAMAPPDIR}/post.sh"
fi

# Download and extract custom config bundle
if [[ ! -z $CS2_CFG_URL ]]; then
    echo "Downloading config pack from ${CS2_CFG_URL}"

    TEMP_DIR=$(mktemp -d)
    TEMP_FILE="${TEMP_DIR}/$(basename ${CS2_CFG_URL})"
    wget -qO "${TEMP_FILE}" "${CS2_CFG_URL}"

    case "${TEMP_FILE}" in
        *.zip)
            echo "Extracting ZIP file..."
            unzip -o -q "${TEMP_FILE}" -d "${STEAMAPPDIR}"
            ;;
        *.tar.gz | *.tgz)
            echo "Extracting TAR.GZ or TGZ file..."
            tar xvzf "${TEMP_FILE}" -C "${STEAMAPPDIR}"
            ;;
        *.tar)
            echo "Extracting TAR file..."
            tar xvf "${TEMP_FILE}" -C "${STEAMAPPDIR}"
            ;;
        *)
            echo "Unsupported file type"
            rm -rf "${TEMP_DIR}"
            exit 1
            ;;
    esac

    rm -rf "${TEMP_DIR}"
fi

# Rewrite Config Files

sed -i -e "s/{{SERVER_HOSTNAME}}/${CS2_SERVERNAME}/g" \
       -e "s/{{SERVER_CHEATS}}/${CS2_CHEATS}/g" \
       -e "s/{{SERVER_HIBERNATE}}/${CS2_SERVER_HIBERNATE}/g" \
       -e "s/{{SERVER_PW}}/${CS2_PW}/g" \
       -e "s/{{SERVER_RCON_PW}}/${CS2_RCONPW}/g" \
       -e "s/{{SERVER_DELTATICKS_ENFORCE}}/${CS2_SERVER_DELTATICKS_ENFORCE}/g" \
       -e "s/{{TV_ENABLE}}/${TV_ENABLE}/g" \
       -e "s/{{TV_PORT}}/${TV_PORT}/g" \
       -e "s/{{TV_AUTORECORD}}/${TV_AUTORECORD}/g" \
       -e "s/{{TV_PW}}/${TV_PW}/g" \
       -e "s/{{TV_RELAY_PW}}/${TV_RELAY_PW}/g" \
       -e "s/{{TV_MAXRATE}}/${TV_MAXRATE}/g" \
       -e "s/{{TV_DELAY}}/${TV_DELAY}/g" \
       -e "s/{{TV_RELAYVOICE}}/${TV_RELAYVOICE}/g" \
       -e "s/{{SERVER_LOG}}/${CS2_LOG}/g" \
       -e "s/{{SERVER_LOG_FILE}}/${CS2_LOG_FILE}/g" \
       -e "s/{{SERVER_LOG_ECHO}}/${CS2_LOG_ECHO}/g" \
       -e "s/{{SERVER_LOG_MONEY}}/${CS2_LOG_MONEY}/g" \
       -e "s/{{SERVER_LOG_DETAIL}}/${CS2_LOG_DETAIL}/g" \
       -e "s/{{SERVER_LOG_ITEMS}}/${CS2_LOG_ITEMS}/g" \
       -e "s/{{SERVER_DISCONNECT_KILLS}}/${CS2_DISCONNECT_KILLS}/g" \
       "${STEAMAPPDIR}"/game/csgo/cfg/server.cfg

if [[ ! -z $CS2_LOG_HTTP_URL ]]; then
    printf 'logaddress_add_http "%s"\n' "${CS2_LOG_HTTP_URL}" >> "${STEAMAPPDIR}"/game/csgo/cfg/server.cfg
fi

if [[ ! -z $CS2_BOT_DIFFICULTY ]] ; then
    sed -i "s/bot_difficulty.*/bot_difficulty ${CS2_BOT_DIFFICULTY}/" "${STEAMAPPDIR}"/game/csgo/cfg/gamemode_*.cfg
fi
if [[ ! -z $CS2_BOT_QUOTA ]] ; then
    sed -ri "s/bot_quota[[:space:]]+.*/bot_quota ${CS2_BOT_QUOTA}/" "${STEAMAPPDIR}"/game/csgo/cfg/gamemode_*.cfg
fi
if [[ ! -z $CS2_BOT_QUOTA_MODE ]] ; then
    sed -i "s/bot_quota_mode.*/bot_quota_mode ${CS2_BOT_QUOTA_MODE}/" "${STEAMAPPDIR}"/game/csgo/cfg/gamemode_*.cfg
fi

# Rewrite tv_delay in all gamemode_*.cfg files
if [[ -n "$TV_DELAY" ]]; then
    for f in "${STEAMAPPDIR}"/game/csgo/cfg/gamemode_*.cfg; do
        [[ -e "$f" ]] || continue
        grep -q "^tv_delay" "$f" \
            && sed -i "s/^tv_delay.*/tv_delay ${TV_DELAY}/" "$f" \
            || echo "tv_delay ${TV_DELAY}" >> "$f"
    done
fi

# Switch to server directory
cd "${STEAMAPPDIR}/game/"

# Pre Hook
source "${STEAMAPPDIR}/pre.sh"

# Construct server arguments

if [[ -z $CS2_GAMEALIAS ]]; then
    # If CS2_GAMEALIAS is undefined then default to CS2_GAMETYPE and CS2_GAMEMODE
    CS2_GAME_MODE_ARGS="+game_type ${CS2_GAMETYPE} +game_mode ${CS2_GAMEMODE}"
else
    # Else, use alias to determine game mode
    CS2_GAME_MODE_ARGS="+game_alias ${CS2_GAMEALIAS}"
fi

if [[ -z $CS2_IP ]]; then
    CS2_IP_ARGS=""
else
    CS2_IP_ARGS="-ip ${CS2_IP}"
fi

if [[ ! -z $SRCDS_TOKEN ]]; then
    SV_SETSTEAMACCOUNT_ARGS="+sv_setsteamaccount ${SRCDS_TOKEN}"
fi

if [[ ! -z $CS2_HOST_WORKSHOP_COLLECTION ]] || [[ ! -z $CS2_HOST_WORKSHOP_MAP ]]; then
    CS2_MP_MATCH_END_CHANGELEVEL="+mp_match_end_changelevel true"   # https://github.com/joedwards32/CS2/issues/57#issuecomment-2245595368
    CS2_STARTMAP="\<empty\>"                                        # https://github.com/joedwards32/CS2/issues/57#issuecomment-2245595368
    CS2_MAPGROUP_ARGS=
else
    CS2_MAPGROUP_ARGS="+mapgroup ${CS2_MAPGROUP}"
fi

if [[ ! -z $CS2_HOST_WORKSHOP_COLLECTION ]]; then
    CS2_HOST_WORKSHOP_COLLECTION_ARGS="+host_workshop_collection ${CS2_HOST_WORKSHOP_COLLECTION}"
fi

if [[ ! -z $CS2_HOST_WORKSHOP_MAP ]]; then
    CS2_HOST_WORKSHOP_MAP_ARGS="+host_workshop_map ${CS2_HOST_WORKSHOP_MAP}"
fi

if [[ ! -z $CS2_PW ]]; then
    CS2_PW_ARGS="+sv_password ${CS2_PW}"
fi

# Start Server

if [[ ! -z $CS2_RCON_PORT ]]; then
    echo "Establishing socat proxy for ${CS2_RCON_PORT} to 127.0.0.1:${CS2_PORT}"
    socat TCP-LISTEN:"${CS2_RCON_PORT}",fork TCP:127.0.0.1:"${CS2_PORT}" &
fi

## Spawnpoint patch: public address of the GameServer's LoadBalancer Service (spec §6.2, §9)
if [[ -s "${SPAWNPOINT_PUBLIC_IP_FILE}" ]]; then
    CS2_ADDITIONAL_ARGS="${CS2_ADDITIONAL_ARGS} +net_public_adr $(< "${SPAWNPOINT_PUBLIC_IP_FILE}")"
fi

echo "Starting CS2 Dedicated Server"
eval "./cs2.sh" -dedicated \
        "${CS2_IP_ARGS}" -port "${CS2_PORT}" \
        -console \
        -usercon \
        -maxplayers "${CS2_MAXPLAYERS}" \
        "${CS2_GAME_MODE_ARGS}" \
        "${CS2_MAPGROUP_ARGS}" \
        +map "${CS2_STARTMAP}" \
        "${CS2_HOST_WORKSHOP_COLLECTION_ARGS}" \
        "${CS2_HOST_WORKSHOP_MAP_ARGS}" \
        "${CS2_MP_MATCH_END_CHANGELEVEL}" \
        +rcon_password "${CS2_RCONPW}" \
        "${SV_SETSTEAMACCOUNT_ARGS}" \
        "${CS2_PW_ARGS}" \
        +sv_lan "${CS2_LAN}" \
        +tv_port "${TV_PORT}" \
        "${CS2_ADDITIONAL_ARGS}"

# Post Hook
source "${STEAMAPPDIR}/post.sh"
