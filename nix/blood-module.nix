# Typed NixOS and nix-darwin modules for the Blood `bitter-logs` primitives.
# Zero TOML: Nix validates every option with lib.types and compiles the result
# directly into a binary Protobuf `ArchiveConfig` (`--config-pb`) via `protoc`.
{ self }:
let
  mkConfigPb = { pkgs, cfg }:
    let
      lib = pkgs.lib;
      quote = s: builtins.toJSON s;
      renderRoot = r: ''
        roots {
          name: ${quote r.name}
          path: ${quote r.path}
          ${lib.concatMapStringsSep "\n  " (g: "ignore_globs: ${quote g}") r.ignoreGlobs}
        }
      '';
      renderTarget = fieldName: t:
        if t.kind == "local" then ''
          ${fieldName} {
            local_dir: ${quote t.path}
          }
        '' else ''
          ${fieldName} {
            ssh {
              destination: ${quote t.destination}
              remote_repo: ${quote t.remoteRepo}
              remote_bin: ${quote t.remoteBin}
              port: ${toString t.port}
            }
          }
        '';
      textproto = ''
        config_version: 1
        required_features: 0
        stream_id: ${quote cfg.streamId}
        repo_dir: ${quote cfg.repoDir}
        ${lib.concatMapStringsSep "\n" renderRoot cfg.roots}
        pack_policy {
          target_pack_bytes: ${toString (cfg.packPolicy.targetPackMiB * 1048576)}
          max_pack_age_seconds: ${toString cfg.packPolicy.maxPackAgeSeconds}
          zstd_level: ${toString cfg.packPolicy.zstdLevel}
          zstd_window_log: ${toString cfg.packPolicy.zstdWindowLog}
          cdc_min_bytes: ${toString cfg.packPolicy.cdcMinBytes}
          cdc_avg_bytes: ${toString cfg.packPolicy.cdcAvgBytes}
          cdc_max_bytes: ${toString cfg.packPolicy.cdcMaxBytes}
          stream_read_bytes: ${toString (cfg.packPolicy.streamReadMiB * 1048576)}
          min_free_bytes: ${toString (cfg.packPolicy.minFreeMiB * 1048576)}
          max_spool_bytes: ${toString (cfg.packPolicy.maxSpoolMiB * 1048576)}
        }
        telemetry {
          enabled: ${if cfg.telemetry.enable then "true" else "false"}
          jsonl_path: ${quote cfg.telemetry.jsonlPath}
        }
        sqlite_page_deltas: ${if cfg.sqlitePageDeltas then "true" else "false"}
        prune_spool_after_replicate: ${if cfg.pruneSpoolAfterReplicate then "true" else "false"}
        ${lib.concatMapStringsSep "\n" (t: renderTarget "required_targets" t) cfg.replicationTargets}
        ${lib.optionalString (cfg.projection.outputDir != "") ''
          projection {
            output_dir: ${quote cfg.projection.outputDir}
            human_label: ${quote cfg.projection.humanLabel}
          }
        ''}
      '';
    in
    pkgs.runCommand "bitter-logs-config-${cfg.streamId}.pb" {
      nativeBuildInputs = [ pkgs.protobuf ];
      passAsFile = [ "textproto" ];
      inherit textproto;
    } ''
      protoc \
        -I ${self}/proto \
        --encode=bitter_lesson_agent_logs.v1.ArchiveConfig \
        ${self}/proto/bitter_lesson_agent_logs/v1/archive.proto \
        < "$textprotoPath" > "$out"
    '';

  sharedOptions = lib: pkgs: {
    enable = lib.mkEnableOption "bitter-logs Blood archive primitives";
    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.bitter-logs;
      description = "The compiled `bitter-logs` Blood binary package.";
    };
    streamId = lib.mkOption {
      type = lib.types.str;
      description = "Unique single-segment stream identifier for this host.";
    };
    repoDir = lib.mkOption {
      type = lib.types.str;
      default = "/var/lib/bitter-logs/spool";
      description = "Local immutable repository or collector spool directory.";
    };
    roots = lib.mkOption {
      type = lib.types.listOf (lib.types.submodule {
        options = {
          name = lib.mkOption { type = lib.types.str; };
          path = lib.mkOption { type = lib.types.str; };
          ignoreGlobs = lib.mkOption {
            type = lib.types.listOf lib.types.str;
            default = [ "*.tmp" ".DS_Store" ];
          };
        };
      });
      default = [ ];
      description = "Source harness directories to capture losslessly.";
    };
    sqlitePageDeltas = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = "Capture live SQLite databases via zero-disk sqlite3_backup incremental page deltas.";
    };
    pruneSpoolAfterReplicate = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Remove local staging spool packs once every configured replication target confirms durable commit (while original harness logs remain untouched on disk).";
    };
    minTargetsForPrune = lib.mkOption {
      type = lib.types.ints.positive;
      default = 1;
      description = "Minimum independent replication targets required before pruning local staging spool packs (1 for workstation staging spools whose originals stay on disk; 2 when pruning without local originals).";
    };
    replicateStream = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Optional single stream ID to replicate; null replicates all streams present in repoDir (required on hub nodes forwarding incoming workstation streams).";
    };
    packPolicy = {
      targetPackMiB = lib.mkOption { type = lib.types.ints.positive; default = 32; };
      maxPackAgeSeconds = lib.mkOption { type = lib.types.ints.unsigned; default = 300; };
      zstdLevel = lib.mkOption { type = lib.types.ints.between 1 19; default = 3; };
      zstdWindowLog = lib.mkOption { type = lib.types.ints.between 10 27; default = 23; };
      cdcMinBytes = lib.mkOption { type = lib.types.ints.positive; default = 16384; };
      cdcAvgBytes = lib.mkOption { type = lib.types.ints.positive; default = 65536; };
      cdcMaxBytes = lib.mkOption { type = lib.types.ints.positive; default = 262144; };
      streamReadMiB = lib.mkOption { type = lib.types.ints.positive; default = 4; };
      minFreeMiB = lib.mkOption { type = lib.types.ints.unsigned; default = 2048; };
      maxSpoolMiB = lib.mkOption { type = lib.types.ints.unsigned; default = 0; };
    };
    replicationTargets = lib.mkOption {
      type = lib.types.listOf (lib.types.submodule {
        options = {
          kind = lib.mkOption { type = lib.types.enum [ "local" "ssh" ]; };
          path = lib.mkOption { type = lib.types.str; default = ""; };
          destination = lib.mkOption { type = lib.types.str; default = ""; };
          remoteRepo = lib.mkOption { type = lib.types.str; default = ""; };
          remoteBin = lib.mkOption { type = lib.types.str; default = "bitter-logs"; };
          port = lib.mkOption { type = lib.types.ints.unsigned; default = 0; };
        };
      });
      default = [ ];
      description = "One or more replication targets (local directories or SSH stdio hubs/archives).";
    };
    projection = {
      enable = lib.mkEnableOption "cursor-based secret-masked projection for rg";
      outputDir = lib.mkOption { type = lib.types.str; default = ""; };
      humanLabel = lib.mkOption { type = lib.types.str; default = "human"; };
      timezone = lib.mkOption { type = lib.types.str; default = ""; };
      streams = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ ];
        description = "Optional list of stream IDs to project; empty projects all streams present in repoDir.";
      };
      compressToolOutput = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Write tool-output-and-context files Zstd-compressed (.zst, searchable with rg -z) while keeping conversation/ uncompressed.";
      };
    };
    telemetry = {
      enable = lib.mkOption { type = lib.types.bool; default = true; };
      jsonlPath = lib.mkOption { type = lib.types.str; default = ""; };
    };
  };

  renderReplicateFlags = lib: cfg:
    let
      toFlags = lib.concatMap (t:
        if t.kind == "local" then [ "--to" t.path ]
        else [ "--to" "ssh://${t.destination}${t.remoteRepo}" "--remote-bin" t.remoteBin ]
          ++ lib.optionals (t.port > 0) [ "--ssh-port" (toString t.port) ]
      ) cfg.replicationTargets;
    in
    [ "--from" cfg.repoDir ]
    ++ lib.optionals (cfg.replicateStream != null && cfg.replicateStream != "") [ "--stream" cfg.replicateStream ]
    ++ toFlags
    ++ lib.optionals cfg.pruneSpoolAfterReplicate [ "--prune-spool" "--min-targets" (toString cfg.minTargetsForPrune) ]
    ++ lib.optionals (cfg.telemetry.jsonlPath != "") [ "--telemetry-jsonl" cfg.telemetry.jsonlPath ];

  renderProjectFlags = lib: cfg:
    [ "--repo" cfg.repoDir "--out" cfg.projection.outputDir "--human-label" cfg.projection.humanLabel ]
    ++ lib.concatMap (s: [ "--stream" s ]) cfg.projection.streams
    ++ lib.optionals (cfg.projection.timezone != "") [ "--timezone" cfg.projection.timezone ]
    ++ lib.optionals cfg.projection.compressToolOutput [ "--compress-tool-output" ]
    ++ lib.optionals (cfg.telemetry.jsonlPath != "") [ "--telemetry-jsonl" cfg.telemetry.jsonlPath ];
in
{
  nixosModule = { config, lib, pkgs, ... }:
    let
      cfg = config.services.bitter-logs;
      configPb = mkConfigPb { inherit pkgs cfg; };
      bin = "${cfg.package}/bin/bitter-logs";
      runner = pkgs.writeShellApplication {
        name = "bitter-logs-cycle";
        runtimeInputs = [ pkgs.openssh ];
        text = ''
          set -euo pipefail
          cap_rc=0
          ${lib.optionalString (cfg.roots != [ ]) ''
            ${lib.escapeShellArgs [ bin "capture" "--config-pb" "${configPb}" ]} || cap_rc=$?
          ''}
          proj_rc=0
          ${lib.optionalString cfg.projection.enable ''
            ${lib.escapeShellArgs ([ bin "project" ] ++ renderProjectFlags lib cfg)} || proj_rc=$?
          ''}
          rep_rc=0
          ${lib.optionalString (cfg.replicationTargets != [ ]) ''
            ${lib.escapeShellArgs ([ bin "replicate" ] ++ renderReplicateFlags lib cfg)} || rep_rc=$?
          ''}
          if [ "$cap_rc" -ne 0 ]; then exit "$cap_rc"; fi
          if [ "$rep_rc" -ne 0 ]; then exit "$rep_rc"; fi
          exit "$proj_rc"
        '';
      };
    in
    {
      options.services.bitter-logs = (sharedOptions lib pkgs) // {
        user = lib.mkOption { type = lib.types.str; };
        group = lib.mkOption { type = lib.types.str; default = "users"; };
        interval = lib.mkOption { type = lib.types.str; default = "15min"; };
        requiresMountsFor = lib.mkOption {
          type = lib.types.listOf lib.types.str;
          default = [ ];
          description = "Mount paths required before running the bitter-logs service.";
        };
        stateDirectory = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          description = "Optional systemd StateDirectory name under /var/lib.";
        };
      };

      config = lib.mkIf cfg.enable {
        assertions = [
          {
            assertion = !(cfg.projection.enable && cfg.pruneSpoolAfterReplicate);
            message = "services.bitter-logs: projection requires a complete repository and cannot run on a pruned collector spool (enable projection on the receiver/hub node instead).";
          }
          {
            assertion = !(cfg.projection.enable && cfg.projection.outputDir == "");
            message = "services.bitter-logs: projection.outputDir must be set when projection.enable is true.";
          }
          {
            assertion = !(cfg.pruneSpoolAfterReplicate && builtins.length cfg.replicationTargets < cfg.minTargetsForPrune);
            message = "services.bitter-logs: pruneSpoolAfterReplicate requires at least minTargetsForPrune independent replicationTargets.";
          }
        ];
        environment.systemPackages = [ cfg.package ];
        systemd.services.bitter-logs = {
          description = "Run bitter-logs lossless capture, replication, and projection cycle";
          unitConfig = lib.optionalAttrs (cfg.requiresMountsFor != [ ]) {
            RequiresMountsFor = cfg.requiresMountsFor;
          };
          serviceConfig = {
            Type = "oneshot";
            User = cfg.user;
            Group = cfg.group;
            Nice = 10;
            IOSchedulingClass = "idle";
            ExecStart = "${runner}/bin/bitter-logs-cycle";
          } // lib.optionalAttrs (cfg.stateDirectory != null) {
            StateDirectory = cfg.stateDirectory;
            StateDirectoryMode = "0700";
          };
        };
        systemd.timers.bitter-logs = {
          wantedBy = [ "timers.target" ];
          timerConfig = {
            OnBootSec = "2min";
            OnUnitInactiveSec = cfg.interval;
          };
        };
      };
    };

  darwinModule = { config, lib, pkgs, ... }:
    let
      cfg = config.services.bitter-logs;
      configPb = mkConfigPb { inherit pkgs cfg; };
      bin = "${cfg.package}/bin/bitter-logs";
      runner = pkgs.writeShellApplication {
        name = "bitter-logs-cycle";
        text = ''
          set -euo pipefail
          cap_rc=0
          ${lib.optionalString (cfg.roots != [ ]) ''
            ${lib.escapeShellArgs [ bin "capture" "--config-pb" "${configPb}" ]} || cap_rc=$?
          ''}
          proj_rc=0
          ${lib.optionalString cfg.projection.enable ''
            ${lib.escapeShellArgs ([ bin "project" ] ++ renderProjectFlags lib cfg)} || proj_rc=$?
          ''}
          rep_rc=0
          ${lib.optionalString (cfg.replicationTargets != [ ]) ''
            ${lib.escapeShellArgs ([ bin "replicate" ] ++ renderReplicateFlags lib cfg)} || rep_rc=$?
          ''}
          if [ "$cap_rc" -ne 0 ]; then exit "$cap_rc"; fi
          if [ "$rep_rc" -ne 0 ]; then exit "$rep_rc"; fi
          exit "$proj_rc"
        '';
      };
    in
    {
      options.services.bitter-logs = (sharedOptions lib pkgs) // {
        intervalSeconds = lib.mkOption { type = lib.types.ints.positive; default = 900; };
        logPath = lib.mkOption {
          type = lib.types.str;
          default = "/Users/${config.system.primaryUser}/Library/Logs/bitter-logs.log";
          description = "Log file path for launchd stdout/stderr.";
        };
      };

      config = lib.mkIf cfg.enable {
        assertions = [
          {
            assertion = !(cfg.projection.enable && cfg.pruneSpoolAfterReplicate);
            message = "services.bitter-logs: projection requires a complete repository and cannot run on a pruned collector spool (enable projection on the receiver/hub node instead).";
          }
          {
            assertion = !(cfg.projection.enable && cfg.projection.outputDir == "");
            message = "services.bitter-logs: projection.outputDir must be set when projection.enable is true.";
          }
          {
            assertion = !(cfg.pruneSpoolAfterReplicate && builtins.length cfg.replicationTargets < cfg.minTargetsForPrune);
            message = "services.bitter-logs: pruneSpoolAfterReplicate requires at least minTargetsForPrune independent replicationTargets.";
          }
        ];
        launchd.user.agents.bitter-logs = {
          serviceConfig = {
            ProgramArguments = [ "${runner}/bin/bitter-logs-cycle" ];
            StartInterval = cfg.intervalSeconds;
            RunAtLoad = true;
            ProcessType = "Background";
            LowPriorityIO = true;
            EnvironmentVariables = {
              HOME = "/Users/${config.system.primaryUser}";
              PATH = "/usr/bin:/bin";
            };
            StandardOutPath = cfg.logPath;
            StandardErrorPath = cfg.logPath;
          };
        };
      };
    };
}
