{
  description = "Hardened Cloudreve for private NixOS NAS deployment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = { self, nixpkgs }:
    let
      supportedSystems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = nixpkgs.lib.genAttrs supportedSystems;
      gitRev = self.shortRev or self.dirtyShortRev or "dirty";
    in
    {
      packages = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          cloudreve = pkgs.callPackage ./nix/package.nix {
            inherit gitRev;
          };
        in
        {
          default = cloudreve;
          inherit cloudreve;
          frontend = cloudreve.frontend;
        });

      nixosModules.default = { config, lib, pkgs, ... }:
        let
          cfg = config.services.cloudreve-hardened;
        in
        {
          options.services.cloudreve-hardened = {
            enable = lib.mkEnableOption "Hardened Cloudreve server";

            package = lib.mkOption {
              type = lib.types.package;
              default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
              description = "Cloudreve package to run.";
            };

            stateDir = lib.mkOption {
              type = lib.types.str;
              default = "/var/lib/cloudreve";
              description = "SSD directory for conf.ini, SQLite DB, cache persistence, and avatars.";
            };

            cacheDir = lib.mkOption {
              type = lib.types.str;
              default = "/var/cache/cloudreve";
              description = "SSD directory for temporary upload chunks and transient files.";
            };

            storageDirs = lib.mkOption {
              type = lib.types.listOf lib.types.str;
              default = [ "/srv/nas/cloudreve" ];
              description = "HDD storage directories allowed read-write access by systemd.";
            };

            configFile = lib.mkOption {
              type = lib.types.str;
              default = "/var/lib/cloudreve/conf.ini";
              description = "Path to Cloudreve conf.ini (must live outside the Nix store; secrets belong out-of-store).";
            };
          };

          config = lib.mkIf cfg.enable {
            users.users.cloudreve = {
              isSystemUser = true;
              group = "cloudreve";
              home = cfg.stateDir;
            };
            users.groups.cloudreve = { };

            systemd.services.cloudreve = {
              description = "Cloudreve file server";
              after = [ "network.target" ];
              wantedBy = [ "multi-user.target" ];

              serviceConfig = {
                Type = "simple";
                User = "cloudreve";
                Group = "cloudreve";
                StateDirectory = "cloudreve";
                StateDirectoryMode = "0750";
                CacheDirectory = "cloudreve";
                CacheDirectoryMode = "0750";
                WorkingDirectory = cfg.stateDir;
                ExecStart = "${lib.getExe cfg.package} -w -c ${cfg.configFile}";
                Restart = "on-failure";
                RestartSec = "5s";

                # Systemd sandboxing while permitting SSD state/cache + HDD blob storage
                NoNewPrivileges = true;
                PrivateTmp = true;
                PrivateDevices = true;
                ProtectSystem = "strict";
                ProtectHome = true;
                ProtectKernelTunables = true;
                ProtectKernelModules = true;
                ProtectControlGroups = true;
                RestrictSUIDSGID = true;
                LockPersonality = true;
                ReadWritePaths = [ cfg.stateDir cfg.cacheDir ] ++ cfg.storageDirs;
              };
            };
          };
        };
    };
}
