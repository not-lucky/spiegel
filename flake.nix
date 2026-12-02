{
  description = "spiegel — stateless, SHA-256 content-addressed HTTP file-sync daemon and remote client";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
  };

  outputs = { self, nixpkgs }:
    let
      supportedSystems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAllSystems = nixpkgs.lib.genAttrs supportedSystems;
      pkgsFor = system: nixpkgs.legacyPackages.${system};
    in
    {
      packages = forAllSystems (system:
        let
          pkgs = pkgsFor system;
          lib = pkgs.lib;
        in
        {
          spiegel = pkgs.buildGoModule {
            pname = "spiegel";
            version = "1.0.0";

            src = lib.cleanSourceWith {
              src = lib.cleanSource ./.;
              filter = path: type:
                let
                  baseName = baseNameOf (toString path);
                in
                !(type == "directory" && (baseName == "bin" || baseName == "result" || baseName == ".spiegel-tmp" || baseName == ".spiegel-trash"));
            };

            vendorHash = "sha256-zYhVFXreKS4jceo41U8tvzoKcdv9D32zgfeWy9TtimY=";

            subPackages = [ "cmd/spiegel" ];

            ldflags = [
              "-s"
              "-w"
            ];

            nativeBuildInputs = [ pkgs.python3 ];

            # Some end-to-end tests invoke python3 and git; provide them in nativeCheckInputs.
            nativeCheckInputs = [
              pkgs.python3
              pkgs.git
            ];

            preCheck = ''
              export HOME="$(mktemp -d)"
            '';

            meta = {
              description = "Stateless, SHA-256 content-addressed HTTP file-sync daemon and remote client";
              homepage = "https://github.com/not-lucky/spiegel";
              license = lib.licenses.mit;
              mainProgram = "spiegel";
              platforms = lib.platforms.unix;
            };
          };

          default = self.packages.${system}.spiegel;
        });

      apps = forAllSystems (system: {
        default = {
          type = "app";
          program = "${self.packages.${system}.spiegel}/bin/spiegel";
        };
        spiegel = self.apps.${system}.default;
      });

      devShells = forAllSystems (system:
        let
          pkgs = pkgsFor system;
        in
        {
          default = pkgs.mkShell {
            packages = [
              pkgs.go
              pkgs.gnumake
              pkgs.python3
              pkgs.git
            ];
          };
        });

      checks = forAllSystems (system: {
        build = self.packages.${system}.spiegel;
      });

      overlays.default = final: _prev: {
        spiegel = self.packages.${final.stdenv.hostPlatform.system}.spiegel;
      };
    };
}
