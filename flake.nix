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
          version = "0.4.1";
          src = ./.;
          vendorHash = "sha256-M21kNsEUJCkcwmNrdurK0D8jYrbSBi4vsBYxomrfdUw=";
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

        checks.alert-rules = pkgs.runCommand "alert-rules"
          { nativeBuildInputs = [ pkgs.prometheus.cli ]; }
          ''
            cd ${./alerts}
            promtool check rules --lint=all --lint-fatal *.yaml
            promtool test rules tests/*.yaml
            touch $out
          '';

        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [ go gopls gotools jq ];
        };
      });
}
