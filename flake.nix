{
  description = "bitter-lesson-agent-logs: ship AI agent logs and project them into secret-masked text for rg";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/fe13242281a67641c0102cdb1087f0ebe586c7df";

  outputs = { self, nixpkgs }:
    let
      systems = [ "aarch64-darwin" "x86_64-darwin" "aarch64-linux" "x86_64-linux" ];
      forAllSystems = nixpkgs.lib.genAttrs systems;
    in
    {
      packages = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          hasBlood = builtins.elem system [ "aarch64-darwin" "x86_64-linux" "aarch64-linux" ];

          stripShebang = path:
            pkgs.lib.removePrefix "#!/usr/bin/env bash\n" (builtins.readFile path);

          # On Linux, bundle openssh because NixOS has no /usr/bin/ssh.
          # On macOS, omit pkgs.openssh so rsync uses Apple's /usr/bin/ssh
          # (which supports macOS-specific ~/.ssh/config directives like UseKeychain).
          sshInputs = pkgs.lib.optionals pkgs.stdenv.hostPlatform.isLinux [ pkgs.openssh ];

          bitter-lesson-agent-logs = pkgs.buildGoModule {
            pname = "bitter-lesson-agent-logs";
            version = "0.1.0-proof";
            src = ./.;
            vendorHash = "sha256-YLTXUNMtg6YGPnB7prEiPkUyFHHdxzl7l820A3OZGpU=";
            env.CGO_ENABLED = "0";
            tags = [ "gore2regex" ];
            # The shipper tests run the real shipper scripts.
            nativeCheckInputs = [ pkgs.rsync pkgs.sqlite ];
            meta = with pkgs.lib; {
              description = "Project AI agent session logs into secret-masked text searchable with rg";
              license = licenses.mit;
              mainProgram = "bitter-lesson-agent-logs";
            };
          };

          ship = pkgs.writeShellApplication {
            name = "bitter-lesson-agent-logs-ship";
            runtimeInputs = [ pkgs.rsync pkgs.sqlite pkgs.coreutils pkgs.gnugrep pkgs.gnused pkgs.findutils ] ++ sshInputs;
            text = stripShebang ./scripts/ship.sh;
          };

          # The skill for one machine at the default paths, as the release
          # archives carry it.
          skill = import ./nix/skill.nix { inherit pkgs; lib = pkgs.lib; } { };

          bitter-logs-pkg = pkgs.lib.optionalAttrs hasBlood {
            bitter-logs = pkgs.callPackage ./nix/blood-package.nix { };
          };

          default = pkgs.symlinkJoin {
            name = "bitter-lesson-agent-logs-bundle";
            paths = [ bitter-lesson-agent-logs ship ];
          };
        in
        {
          inherit default bitter-lesson-agent-logs ship skill;
        } // bitter-logs-pkg
      );

      # Everything the
      # pre-commit hook and the release script need. Entering the shell points
      # git at the tracked hooks.
      devShells = forAllSystems (system:
        let pkgs = nixpkgs.legacyPackages.${system};
        in {
          default = pkgs.mkShell {
            packages = with pkgs; [ go buf protoc-gen-go shellcheck gitleaks gh sqlite zstd ripgrep ];
            shellHook = ''
              git config core.hooksPath .githooks
            '';
          };
        });

      lib.mkSkill = { pkgs, ... }@args:
        import ./nix/skill.nix { inherit pkgs; lib = pkgs.lib; } (builtins.removeAttrs args [ "pkgs" ]);

      darwinModules.default = import ./nix/darwin-module.nix { inherit self; };
      nixosModules.default = import ./nix/nixos-module.nix { inherit self; };
      darwinModules.bitter-logs = (import ./nix/blood-module.nix { inherit self; }).darwinModule;
      nixosModules.bitter-logs = (import ./nix/blood-module.nix { inherit self; }).nixosModule;
    };
}
