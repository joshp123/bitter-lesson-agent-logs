# Unified nix-darwin module: supports both ship-only fleet Macs (never builds
# Go/gitleaks) and single-machine Macs (shipper + local projection).
{ self }:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.bitter-lesson-agent-logs;
  pkgSet = self.packages.${pkgs.stdenv.hostPlatform.system};
  shipHome = "/Users/${cfg.shipper.user}";
  projHome = "/Users/${cfg.projection.user}";

  extraSourcesEnv =
    lib.concatStringsSep "\n" (lib.mapAttrsToList (name: path: "${name}=${path}") cfg.shipper.extraSources);

  shipEnvironment =
    {
      # /usr/bin for Apple's ssh (Keychain / macOS ssh_config support).
      PATH = "/usr/bin:/bin";
      HOME = shipHome;
      BITTER_LESSON_AGENT_LOGS_DEST = cfg.shipper.destination;
    }
    // lib.optionalAttrs (cfg.shipper.machine != null) {
      BITTER_LESSON_AGENT_LOGS_MACHINE = cfg.shipper.machine;
    }
    // lib.optionalAttrs cfg.shipper.t3.enable {
      BITTER_LESSON_AGENT_LOGS_T3_COPY = cfg.shipper.t3.copyPath;
    }
    // lib.optionalAttrs (cfg.shipper.t3.database != null) {
      BITTER_LESSON_AGENT_LOGS_T3_DB = cfg.shipper.t3.database;
    }
    // lib.optionalAttrs (cfg.shipper.extraSources != { }) {
      BITTER_LESSON_AGENT_LOGS_EXTRA_SOURCES = extraSourcesEnv;
    };

  projectionArgs =
    [ "${pkgSet.bitter-lesson-agent-logs}/bin/bitter-lesson-agent-logs" "-human-label" cfg.projection.humanLabel ]
    ++ lib.optionals (cfg.projection.timezone != null) [ "-timezone" cfg.projection.timezone ]
    ++ [ cfg.projection.rawDir cfg.projection.outputDir ];
in
{
  options.services.bitter-lesson-agent-logs = {
    shipper = {
      enable = lib.mkEnableOption "shipping this Mac's raw AI agent logs";
      user = lib.mkOption {
        type = lib.types.str;
        default = config.system.primaryUser;
      };
      machine = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = config.networking.localHostName;
        description = "Folder name for this Mac in the archive. When null, the shipper asks macOS for its local host name.";
      };
      destination = lib.mkOption {
        type = lib.types.str;
        default = "${shipHome}/.local/share/bitter-lesson-agent-logs/raw";
        example = "user@log-host:/srv/agent-logs";
      };
      intervalSeconds = lib.mkOption {
        type = lib.types.int;
        default = 60;
      };
      extraSources = lib.mkOption {
        type = lib.types.attrsOf lib.types.str;
        default = { };
      };
      logFile = lib.mkOption {
        type = lib.types.str;
        default = "${shipHome}/Library/Logs/bitter-lesson-agent-logs-ship.log";
      };
      t3 = {
        enable = lib.mkEnableOption "shipping T3 Code thread and message tables";
        intervalSeconds = lib.mkOption {
          type = lib.types.int;
          default = 3600;
        };
        copyPath = lib.mkOption {
          type = lib.types.str;
          # Not under Library/Caches, which macOS may empty: this copy keeps
          # threads T3 has deleted.
          default = "${shipHome}/.local/state/bitter-lesson-agent-logs/t3-threads-and-messages.sqlite";
        };
        database = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
        };
      };
    };

    projection = {
      enable = lib.mkEnableOption "building the searchable, secret-masked projection on this Mac";
      user = lib.mkOption {
        type = lib.types.str;
        default = config.system.primaryUser;
      };
      rawDir = lib.mkOption {
        type = lib.types.str;
        default = cfg.shipper.destination;
      };
      outputDir = lib.mkOption {
        type = lib.types.str;
        default = "${projHome}/.local/share/bitter-lesson-agent-logs/projection";
      };
      intervalSeconds = lib.mkOption {
        type = lib.types.int;
        default = 60;
      };
      humanLabel = lib.mkOption {
        type = lib.types.str;
        default = "human";
      };
      timezone = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
      };
      logFile = lib.mkOption {
        type = lib.types.str;
        default = "${projHome}/Library/Logs/bitter-lesson-agent-logs-projection.log";
      };
    };
  };

  config = lib.mkMerge [
    (lib.mkIf cfg.shipper.enable {
      launchd.user.agents.bitter-lesson-agent-logs-ship.serviceConfig = {
        ProgramArguments = [ "${pkgSet.ship}/bin/bitter-lesson-agent-logs-ship" ];
        StartInterval = cfg.shipper.intervalSeconds;
        RunAtLoad = true;
        ProcessType = "Background";
        LowPriorityIO = true;
        EnvironmentVariables = shipEnvironment;
        StandardOutPath = cfg.shipper.logFile;
        StandardErrorPath = cfg.shipper.logFile;
      };

      launchd.user.agents.bitter-lesson-agent-logs-ship-t3 = lib.mkIf cfg.shipper.t3.enable {
        serviceConfig = {
          ProgramArguments = [ "${pkgSet.ship}/bin/bitter-lesson-agent-logs-ship" "t3" ];
          StartInterval = cfg.shipper.t3.intervalSeconds;
          RunAtLoad = true;
          ProcessType = "Background";
          LowPriorityIO = true;
          EnvironmentVariables = shipEnvironment;
          StandardOutPath = cfg.shipper.logFile;
          StandardErrorPath = cfg.shipper.logFile;
        };
      };
    })

    (lib.mkIf cfg.projection.enable {
      environment.systemPackages = [ pkgs.ripgrep pkgSet.bitter-lesson-agent-logs ];

      launchd.user.agents.bitter-lesson-agent-logs-projection.serviceConfig = {
        ProgramArguments = projectionArgs;
        StartInterval = cfg.projection.intervalSeconds;
        RunAtLoad = true;
        ProcessType = "Background";
        LowPriorityIO = true;
        EnvironmentVariables = {
          HOME = projHome;
        };
        StandardOutPath = cfg.projection.logFile;
        StandardErrorPath = cfg.projection.logFile;
      };
    })
  ];
}
