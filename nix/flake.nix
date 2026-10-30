{
  description = "The Go toolchain this repository builds with";

  # Pinned to the same nixpkgs revision devbox.lock resolves the rest of the
  # toolchain against, so the flake and devbox agree on stdenv.
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/c27cdad491a991b11ed731760aa2ef8db0cb0410";

  outputs =
    { self, nixpkgs }:
    let
      # Keep in step with the `go` directive in go.work and every go.mod.
      goVersion = "1.27.1";

      systems = [
        "aarch64-darwin"
        "x86_64-darwin"
        "aarch64-linux"
        "x86_64-linux"
      ];

      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAllSystems (pkgs: rec {
        # nixpkgs only carries 1.27.0, so take its Go derivation and swap in the
        # point release. Bump goVersion and hash together; the hash comes from
        # `nix store prefetch-file https://go.dev/dl/go<goVersion>.src.tar.gz`.
        go = pkgs.go_1_27.overrideAttrs {
          version = goVersion;

          src = pkgs.fetchurl {
            url = "https://go.dev/dl/go${goVersion}.src.tar.gz";
            hash = "sha256-TkCKuuEm2Ra2FkYnGT8sVPDjyhMS1pO4bbRfhiqyOLE=";
          };
        };

        # golangci-lint refuses to analyse a module whose Go version is newer
        # than the toolchain it was built with, and nixpkgs builds it against
        # the minor release. Rebuilding it against the Go above keeps `just
        # lint` working on a patch-pinned module.
        golangci-lint = pkgs.golangci-lint.override {
          buildGo127Module = pkgs.buildGo127Module.override { inherit go; };
        };

        default = go;
      });
    };
}
