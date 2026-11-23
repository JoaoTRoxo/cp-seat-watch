{ config, lib, pkgs, ... }:

let
  cfg = config.services.cp-seat-watch;
  jsonFormat = pkgs.formats.json { };
  configFile = jsonFormat.generate "cp-seat-watch-config.json" cfg.settings;
in
{
  options.services.cp-seat-watch = {
    enable = lib.mkEnableOption "CP seat watcher (cp.pt)";

    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ./package.nix { };
      description = "The cp-seat-watch package to run.";
    };

    mode = lib.mkOption {
      type = lib.types.enum [ "bot" "watch" ];
      default = "bot";
      description = ''
        "bot" runs the interactive Telegram bot (starts idle and waits for
        commands to list trains, probe, watch, or reserve). "watch" runs the
        headless polling loop directly from settings.
      '';
    };

    settings = lib.mkOption {
      type = jsonFormat.type;
      default = { };
      description = ''
        Non-secret configuration serialized to config.json. Put secrets
        (CP_TELEGRAM_BOT_TOKEN, CP_TELEGRAM_CHAT_ID, CP_CARD, CP_PASSENGER_ID,
        CP_PASSENGER_NAME, CP_USER, CP_PASS) in environmentFile instead.
      '';
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional EnvironmentFile (e.g. an agenix secret) with tokens and CP credentials.";
    };

    stateless = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Keep all state strictly in memory with zero disk writes. When false in
        bot mode, only route/active-watch changes are written to StateDirectory
        (never on poll ticks, and CP auth tokens stay in memory when CP_USER
        and CP_PASS are provided).
      '';
    };

    quiet = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = "Suppress routine stdout/journald logs (updates go via Telegram).";
    };
  };

  config = lib.mkIf cfg.enable {
    systemd.services.cp-seat-watch = {
      description = "CP seat watcher and Telegram bot (cp.pt)";
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];

      environment = {
        GOMAXPROCS = "1";
        GOGC = "25";
        GOMEMLIMIT = "12MiB";
      };

      serviceConfig = {
        Type = "simple";
        ExecStart = lib.concatStringsSep " " (
          [ "${lib.getExe cfg.package}" cfg.mode "-c" "${configFile}" ]
          ++ lib.optional cfg.stateless "--stateless"
          ++ lib.optional cfg.quiet "--quiet"
        );
        DynamicUser = true;
        Restart = "always";
        RestartSec = 30;
        MemoryMax = "32M";

        # Hardening
        NoNewPrivileges = true;
        PrivateTmp = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectControlGroups = true;
        RestrictNamespaces = true;
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        RestrictAddressFamilies = [ "AF_INET" "AF_INET6" ];
        SystemCallArchitectures = "native";
      }
      // lib.optionalAttrs (cfg.environmentFile != null) {
        EnvironmentFile = cfg.environmentFile;
      }
      // lib.optionalAttrs (!cfg.stateless) {
        StateDirectory = "cp-seat-watch";
      };
    };
  };
}
