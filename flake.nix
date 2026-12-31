{
  description = "Prometheus/OTEL exporter for Claude.ai session and weekly usage metrics";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = nixpkgs.legacyPackages.${system};

        claude-usage-exporter = pkgs.buildGoModule {
          pname = "claude-usage-exporter";
          version = "0.3.0";
          src = ./.;
          # Run `nix build` once to get the correct hash from the error message.
          vendorHash = "sha256-uizqCZGsRgVJx6a+0m6YlXyhEx7VMt7N4WBXLZo6658=";
          env.CGO_ENABLED = "0";
          ldflags = [ "-s" "-w" ];
          meta.mainProgram = "claude-usage-exporter";
        };
      in
      {
        packages = {
          default = claude-usage-exporter;

          dockerImage = pkgs.dockerTools.buildLayeredImage {
            name = "claude-usage-exporter";
            tag = "latest";
            # cacert is required for HTTPS calls to claude.ai and auth.openai.com
            contents = [ claude-usage-exporter pkgs.cacert ];
            config = {
              Entrypoint = [ (pkgs.lib.getExe claude-usage-exporter) ];
              ExposedPorts."9091/tcp" = {};
              Env = [
                "ACCOUNTS_FILE=/config/accounts.yaml"
                "CODEX_LOGIN_DIR=/var/lib/claude-usage-exporter/codex"
                "LISTEN_ADDR=:9091"
              ];
            };
          };
        };

        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [ go gopls gotools jq ];
        };
      });
}
