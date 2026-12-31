{
  description = "ghostaudio: macOS-native local audio daemon, Sonos S2 LAN controller, CLI, TUI, and read-only MCP server";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = {
    self,
    nixpkgs,
  }: let
    supportedSystems = ["aarch64-darwin" "x86_64-darwin"];
    forEachSupportedSystem = f:
      nixpkgs.lib.genAttrs supportedSystems (system:
        f {
          pkgs = import nixpkgs {inherit system;};
          inherit system;
        });
  in {
    devShells = forEachSupportedSystem ({pkgs, ...}: {
      default = pkgs.mkShell {
        packages = with pkgs; [
          go
          go-tools
          go-task
          git
          yt-dlp
          sqlite
        ];
        shellHook = ''
          if [ -d .git ] && [ -d .githooks ]; then
            git config core.hooksPath .githooks
          fi
        '';
      };
    });

    packages = forEachSupportedSystem ({pkgs, ...}: {
      default = pkgs.buildGoModule {
        pname = "ghostaudio";
        version = "0.2.0";
        src = ./.;
        vendorHash = "sha256-14kCoxYVnVE97+b2+eJAh0dwrrdsw8pjSX72kTvaKPE=";
        env = {
          CGO_ENABLED = "1";
        };
        tags = ["sqlite_fts5"];
        subPackages = ["cmd/ghostaudio"];
        ldflags = ["-s" "-w" "-X main.version=0.2.0"];
      };

      # GC-rooted helper profile built outside GhostAudio.app so codesign stays
      # pure and nix-collect-garbage never breaks yt-dlp.
      helpers = pkgs.symlinkJoin {
        name = "ghostaudio-helpers-0.1.0";
        paths = with pkgs; [
          yt-dlp
        ];
      };
    });

    checks = forEachSupportedSystem ({system, ...}: {
      package = self.packages.${system}.default;
      helpers = self.packages.${system}.helpers;
    });
  };
}
