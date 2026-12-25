{
  description = "Development tools for morpha-server";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  outputs = { nixpkgs, ... }:
    let systems = [ "aarch64-darwin" "x86_64-darwin" "aarch64-linux" "x86_64-linux" ];
    in {
      devShells = nixpkgs.lib.genAttrs systems (system:
        let pkgs = import nixpkgs { inherit system; }; in {
          default = pkgs.mkShellNoCC {
            packages = [ pkgs.go pkgs.jq pkgs.curl ];
            shellHook = ''
              export GOCACHE="$PWD/.cache/go-build"
              export GOPATH="$PWD/.cache/go"
            '';
          };
        });
    };
}
