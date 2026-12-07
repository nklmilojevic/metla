{ self }:
{ config
, lib
, pkgs
, ...
}:

let
  inherit (lib) mkEnableOption mkIf mkOption types;

  cfg = config.programs.metla;
  toml = pkgs.formats.toml { };

  homeDir = config.home.homeDirectory;
  userName = config.home.username;
  logDir = "${homeDir}/Library/Logs/metla";

  defaultSchedulePath = [
    "${homeDir}/.nix-profile/bin"
    "/etc/profiles/per-user/${userName}/bin"
    "/run/current-system/sw/bin"
    "/nix/var/nix/profiles/default/bin"
    "${homeDir}/.cargo/bin"
    "${homeDir}/.local/bin"
    "${homeDir}/go/bin"
    "/opt/homebrew/bin"
    "/opt/homebrew/sbin"
    "/usr/local/bin"
    "/usr/bin"
    "/bin"
    "/usr/sbin"
    "/sbin"
  ];

  schedulePath = lib.concatStringsSep ":" (cfg.schedule.path ++ defaultSchedulePath);
  sweepArgs = [ "${lib.getExe cfg.package}" "sweep" "--yes" "--if-needed" ] ++ cfg.schedule.extraArgs;
  cleanSettings = lib.filterAttrs (_: v: v != null) cfg.settings;
in
{
  options.programs.metla = {
    enable = mkEnableOption "metla, a git worktree and build-cache sweeper";

    package = mkOption {
      type = types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      defaultText = lib.literalExpression "metla.packages.\${system}.default";
      description = "The metla package.";
    };

    settings = mkOption {
      type = types.submodule {
        freeformType = toml.type;
        options = {
          roots = mkOption {
            type = types.nullOr (types.listOf types.str);
            default = null;
            example = [ "~/dev" "~/src" ];
            description = "Directories scanned when no path is given. metla's default is `~/dev`.";
          };
          max_depth = mkOption {
            type = types.nullOr types.ints.positive;
            default = null;
            description = "Directory levels searched below each root. metla's default is 3.";
          };
          protect_branches = mkOption {
            type = types.nullOr (types.listOf types.str);
            default = null;
            example = [ "main" "release/*" ];
            description = "Branch globs whose worktrees are never removed. Replaces metla's list (main, master, develop, trunk).";
          };
          prs = mkOption {
            type = types.nullOr types.bool;
            default = null;
            description = "Ask gh for the pull request of branches git cannot prove merged.";
          };
        };
      };
      default = { };
      description = ''
        Written to `~/.config/metla/config.toml`; unset options keep metla's
        defaults. Other keys (`skip`, `ignore_dirty`, `patch_limit`, `clean`,
        `sweep`) pass through as they are. `metla config show` prints the result.
      '';
    };

    schedule = {
      enable = mkEnableOption "periodic `metla sweep` via launchd (macOS) or systemd (Linux)";

      interval = mkOption {
        type = types.ints.positive;
        default = 300;
        description = ''
          Seconds between free-space checks (default: 300). Each run passes
          `--if-needed`, so a full sweep happens only when the disk is low or
          the last one is older than `sweep.full_interval` (default 1h).
        '';
      };

      runAtLoad = mkOption {
        type = types.bool;
        default = false;
        description = "Whether launchd runs a sweep immediately on login/load.";
      };

      extraArgs = mkOption {
        type = types.listOf types.str;
        default = [ ];
        example = [ "--low-disk-gb" "50" ];
        description = "Extra CLI arguments appended to `metla sweep --yes --if-needed`.";
      };

      path = mkOption {
        type = types.listOf types.str;
        default = [ ];
        description = "Extra directories prepended to PATH in the scheduled environment.";
      };
    };
  };

  config = mkIf cfg.enable {
    home.packages = [ cfg.package ];

    xdg.configFile."metla/config.toml" = mkIf (cleanSettings != { }) {
      source = toml.generate "metla-config.toml" cleanSettings;
    };

    # launchd does not create the parent directory of StandardOutPath.
    home.activation.metlaLogDir = mkIf (cfg.schedule.enable && pkgs.stdenv.isDarwin) (
      lib.hm.dag.entryBefore [ "setupLaunchAgents" ] ''
        run mkdir -p ${lib.escapeShellArg logDir}
      ''
    );

    launchd.agents.metla = mkIf (cfg.schedule.enable && pkgs.stdenv.isDarwin) {
      enable = true;
      config = {
        Label = "dev.metla.sweep";
        ProgramArguments = sweepArgs;
        StartInterval = cfg.schedule.interval;
        RunAtLoad = cfg.schedule.runAtLoad;
        ProcessType = "Background";
        LowPriorityIO = true;
        Nice = 10;
        EnvironmentVariables.PATH = schedulePath;
        StandardOutPath = "${logDir}/sweep.log";
        StandardErrorPath = "${logDir}/sweep.err.log";
      };
    };

    systemd.user.services.metla-sweep = mkIf (cfg.schedule.enable && pkgs.stdenv.isLinux) {
      Unit.Description = "metla periodic workspace and cache sweep";
      Service = {
        Type = "oneshot";
        ExecStart = lib.escapeShellArgs sweepArgs;
        Environment = "PATH=${schedulePath}";
        Nice = 10;
        IOSchedulingClass = "idle";
      };
    };

    systemd.user.timers.metla-sweep = mkIf (cfg.schedule.enable && pkgs.stdenv.isLinux) {
      Unit.Description = "Run metla sweep periodically";
      Timer = {
        OnBootSec = "10min";
        OnUnitActiveSec = "${toString cfg.schedule.interval}s";
        RandomizedDelaySec = "5min";
        Persistent = true;
      };
      Install.WantedBy = [ "timers.target" ];
    };
  };
}
