# Evaluates the Home Manager module with sample configs and checks what it
# renders, including the periodic launchd / systemd schedule.
{ pkgs, self, home-manager }:

let
  eval = extra: (home-manager.lib.homeManagerConfiguration {
    inherit pkgs;
    modules = [
      self.homeManagerModules.default
      {
        home.username = "test";
        home.homeDirectory = if pkgs.stdenv.isDarwin then "/Users/test" else "/home/test";
        home.stateVersion = "26.05";
        programs.metla = {
          enable = true;
        } // extra;
      }
    ];
  }).config;

  cfg = eval {
    settings = {
      roots = [ "~/dev" "~/src" ];
      max_depth = 2;
      protect_branches = [ "main" "release/*" ];
      prs = true;
      skip = [ "third_party" ];
    };
  };

  bare = eval { settings = { }; };

  scheduled = eval {
    schedule = {
      enable = true;
      interval = 3600;
    };
    settings = {
      sweep.low_disk_gb = 50;
    };
  };

  scheduleOK =
    if pkgs.stdenv.isDarwin then
      scheduled.launchd.agents.metla.enable
      && scheduled.launchd.agents.metla.config.Label == "dev.metla.sweep"
      && scheduled.launchd.agents.metla.config.StartInterval == 3600
      && scheduled.launchd.agents.metla.config.LowPriorityIO
    else
      scheduled.systemd.user.timers.metla-sweep.Timer.OnUnitActiveSec == "3600s";
in
assert pkgs.lib.assertMsg (builtins.elem cfg.programs.metla.package cfg.home.packages) "package not installed";
assert pkgs.lib.assertMsg (!(bare.xdg.configFile ? "metla/config.toml")) "empty settings must not write a config file";
assert pkgs.lib.assertMsg scheduleOK "schedule service/timer was not configured as expected";
pkgs.runCommand "metla-hm-module-check" { nativeBuildInputs = [ pkgs.diffutils ]; } ''
  diff -u ${./config.golden.toml} ${cfg.xdg.configFile."metla/config.toml".source}
  grep -q 'low_disk_gb = 50' ${scheduled.xdg.configFile."metla/config.toml".source}
  touch $out
''
