# Unified NixOS module: supports single-machine local setups and multi-machine
# hub/NAS setups (no hardcoded NFS mounts; mount config stays in host config).
{ self }:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.bitter-lesson-agent-logs;
  pkgSet = self.packages.${pkgs.stdenv.hostPlatform.system};

  varLibSubdir = dir:
    let
      stripped = lib.removePrefix "/var/lib/" dir;
    in
    if lib.hasPrefix "/var/lib/" dir && stripped != "" && !(lib.hasInfix "/" stripped) then
      stripped
    else
      null;

  isLocalDest = !(lib.hasInfix ":" cfg.shipper.destination);
  shipVarLib = if isLocalDest then varLibSubdir cfg.shipper.destination else null;
  projVarLib = varLibSubdir cfg.projection.outputDir;

  extraSourcesEnv =
    lib.concatStringsSep "\n" (lib.mapAttrsToList (name: path: "${name}=${path}") cfg.shipper.extraSources);

  shipEnvironment =
    {
      HOME = cfg.shipper.home;
      BITTER_LESSON_AGENT_LOGS_MACHINE = cfg.shipper.machine;
      BITTER_LESSON_AGENT_LOGS_DEST = cfg.shipper.destination;
    }
    // lib.optionalAttrs cfg.shipper.t3.enable {
      BITTER_LESSON_AGENT_LOGS_T3_COPY = "/var/lib/bitter-lesson-agent-logs-ship/t3-threads-and-messages.sqlite";
    }
    // lib.optionalAttrs (cfg.shipper.t3.database != null) {
      BITTER_LESSON_AGENT_LOGS_T3_DB = cfg.shipper.t3.database;
    }
    // lib.optionalAttrs (cfg.shipper.extraSources != { }) {
      BITTER_LESSON_AGENT_LOGS_EXTRA_SOURCES = extraSourcesEnv;
    };

  shippingSandbox =
    {
      Type = "oneshot";
      User = cfg.shipper.user;
      Group = cfg.shipper.group;
      ProtectSystem = "strict";
      Nice = 10;
      IOSchedulingClass = "idle";
    }
    // lib.optionalAttrs (isLocalDest && cfg.shipper.sandboxToMachineDir) {
      ReadOnlyPaths = [ cfg.shipper.destination ];
      ReadWritePaths = [ "${cfg.shipper.destination}/${cfg.shipper.machine}" ];
    }
    // lib.optionalAttrs (isLocalDest && !cfg.shipper.sandboxToMachineDir && shipVarLib != null) {
      StateDirectory = shipVarLib;
      StateDirectoryMode = "0700";
    }
    // lib.optionalAttrs (isLocalDest && !cfg.shipper.sandboxToMachineDir && shipVarLib == null) {
      ReadWritePaths = [ cfg.shipper.destination ];
    };

  projectionExecStart = extraFlags: lib.escapeShellArgs (
    [ "${pkgSet.bitter-lesson-agent-logs}/bin/bitter-lesson-agent-logs" "-human-label" cfg.projection.humanLabel ]
    ++ lib.optionals (cfg.projection.timezone != null) [ "-timezone" cfg.projection.timezone ]
    ++ extraFlags
    ++ [ cfg.projection.rawDir cfg.projection.outputDir ]
  );
in
{
  options.services.bitter-lesson-agent-logs = {
    shipper = {
      enable = lib.mkEnableOption "shipping this host's raw AI agent logs";
      user = lib.mkOption { type = lib.types.str; };
      group = lib.mkOption { type = lib.types.str; default = "users"; };
      home = lib.mkOption {
        type = lib.types.str;
        default = config.users.users.${cfg.shipper.user}.home;
      };
      machine = lib.mkOption {
        type = lib.types.str;
        default = config.networking.hostName;
      };
      destination = lib.mkOption {
        type = lib.types.str;
        default = "/var/lib/bitter-lesson-agent-logs-raw";
      };
      sandboxToMachineDir = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "When destination is a shared multi-machine store (e.g. a NAS mount), mount destination read-only and grant write access only to <destination>/<machine>.";
      };
      requiresMountsFor = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ ];
      };
      interval = lib.mkOption {
        type = lib.types.str;
        default = "1min";
      };
      onBootSec = lib.mkOption {
        type = lib.types.str;
        default = "2min";
      };
      extraSources = lib.mkOption {
        type = lib.types.attrsOf lib.types.str;
        default = { };
      };
      t3 = {
        enable = lib.mkEnableOption "shipping T3 Code thread and message tables";
        interval = lib.mkOption {
          type = lib.types.str;
          default = "5min";
        };
        onBootSec = lib.mkOption {
          type = lib.types.str;
          default = "5min";
        };
        database = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
        };
      };
    };

    projection = {
      enable = lib.mkEnableOption "building the searchable, secret-masked agent log projection";
      user = lib.mkOption { type = lib.types.str; };
      group = lib.mkOption { type = lib.types.str; default = "users"; };
      rawDir = lib.mkOption {
        type = lib.types.str;
        default = cfg.shipper.destination;
      };
      outputDir = lib.mkOption {
        type = lib.types.str;
        default = "/var/lib/bitter-lesson-agent-logs";
      };
      humanLabel = lib.mkOption {
        type = lib.types.str;
        default = "human";
      };
      timezone = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
      };
      requiresMountsFor = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ ];
      };
      interval = lib.mkOption {
        type = lib.types.str;
        default = "1min";
      };
      onBootSec = lib.mkOption {
        type = lib.types.str;
        default = "2min";
      };
    };
  };

  config = lib.mkMerge [
    (lib.mkIf cfg.shipper.enable {
      systemd.tmpfiles.rules = lib.optional (isLocalDest && !cfg.shipper.sandboxToMachineDir && shipVarLib != null)
        "d ${cfg.shipper.destination} 0700 ${cfg.shipper.user} ${cfg.shipper.group} -";

      systemd.services.bitter-lesson-agent-logs-ship = {
        description = "Ship this machine's raw AI agent session logs";
        unitConfig = lib.optionalAttrs (cfg.shipper.requiresMountsFor != [ ]) {
          RequiresMountsFor = cfg.shipper.requiresMountsFor;
        };
        environment = shipEnvironment;
        serviceConfig = shippingSandbox // {
          ExecStart = "${pkgSet.ship}/bin/bitter-lesson-agent-logs-ship";
        };
      };
      systemd.timers.bitter-lesson-agent-logs-ship = {
        wantedBy = [ "timers.target" ];
        timerConfig = {
          OnBootSec = cfg.shipper.onBootSec;
          OnUnitInactiveSec = cfg.shipper.interval;
        };
      };

      systemd.services.bitter-lesson-agent-logs-ship-t3 = lib.mkIf cfg.shipper.t3.enable {
        description = "Ship this machine's T3 Code thread and message tables";
        unitConfig = lib.optionalAttrs (cfg.shipper.requiresMountsFor != [ ]) {
          RequiresMountsFor = cfg.shipper.requiresMountsFor;
        };
        environment = shipEnvironment;
        serviceConfig = shippingSandbox // {
          # State, not cache: the copy keeps threads T3 has deleted.
          StateDirectory = lib.toList (shippingSandbox.StateDirectory or [ ]) ++ [ "bitter-lesson-agent-logs-ship" ];
          StateDirectoryMode = "0700";
          ExecStart = "${pkgSet.ship}/bin/bitter-lesson-agent-logs-ship t3";
        };
      };
      systemd.timers.bitter-lesson-agent-logs-ship-t3 = lib.mkIf cfg.shipper.t3.enable {
        wantedBy = [ "timers.target" ];
        timerConfig = {
          OnBootSec = cfg.shipper.t3.onBootSec;
          OnUnitActiveSec = cfg.shipper.t3.interval;
        };
      };
    })

    (lib.mkIf cfg.projection.enable {
      environment.systemPackages = [ pkgs.ripgrep pkgs.zstd pkgSet.bitter-lesson-agent-logs ];

      systemd.services = let
        projectionService = description: execStart: {
          inherit description;
          restartIfChanged = false;
          unitConfig = lib.optionalAttrs (cfg.projection.requiresMountsFor != [ ]) {
            RequiresMountsFor = cfg.projection.requiresMountsFor;
          };
          serviceConfig =
            {
              Type = "oneshot";
              User = cfg.projection.user;
              Group = cfg.projection.group;
              ProtectSystem = "strict";
              ReadOnlyPaths = [ cfg.projection.rawDir ];
              PrivateTmp = true;
              ExecStart = execStart;
              Nice = 19;
              IOSchedulingClass = "idle";
              TimeoutStartSec = "infinity";
            }
            // lib.optionalAttrs (projVarLib != null) {
              StateDirectory = projVarLib;
              StateDirectoryMode = "0700";
            }
            // lib.optionalAttrs (projVarLib == null) {
              ReadWritePaths = [ cfg.projection.outputDir ];
            };
        };
      in {
        bitter-lesson-agent-logs-projection =
          projectionService "Build searchable, secret-masked AI agent log projection" (projectionExecStart [ ]);
        # Never started by a timer: `systemctl start bitter-lesson-agent-logs-reproject`
        # rebuilds every file once, with the same settings as the timer's runs.
        bitter-lesson-agent-logs-reproject =
          projectionService "Rebuild the whole AI agent log projection" (projectionExecStart [ "-reproject" ]);
      };
      systemd.timers.bitter-lesson-agent-logs-projection = {
        wantedBy = [ "timers.target" ];
        timerConfig = {
          OnBootSec = cfg.projection.onBootSec;
          OnUnitInactiveSec = cfg.projection.interval;
        };
      };
    })
  ];
}
