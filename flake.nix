{
  description = "A simple Go application flake";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:

    flake-utils.lib.eachDefaultSystem
      (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          packages.default = pkgs.buildGoModule {
            pname = "streamy";
            version = "0.0.1";
            src = ./.;
            vendorSha256 = pkgs.lib.fakeSha256;
          };

          devShells.default = pkgs.mkShell {
            buildInputs = [
              # Language
              pkgs.go_1_24
            ];

            packages = [
              # Utilities
              pkgs.atlas
              pkgs.golangci-lint
              # pkgs.pre-commit

              # Linters & Formatters
              # pkgs.sqruff
            ];

            GO_PKG_NAME = "github.com/Franco-from-Owlish/streamy";

            shellHook = ''
              echo "Nix flake for Streamy backend is ready."
              echo "Available versions:"
              go version
              atlas version
              golangci-lint --version

              echo "Installing pre-commit hooks..."
              pre-commit install || echo "Pre-commit hooks already installed";
            '';
          };
        });
}
