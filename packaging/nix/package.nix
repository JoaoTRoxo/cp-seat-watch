{ lib, buildGoModule }:

buildGoModule {
  pname = "cp-seat-watch";
  version = "0.2.0";

  src = lib.cleanSource ../..;

  # Zero external Go dependencies.
  vendorHash = null;

  env = {
    CGO_ENABLED = "0";
    # Keep binaries x86-64-v1 safe (Core 2 Quad Q6600 / Kentsfield).
    GOAMD64 = "v1";
  };
  ldflags = [ "-s" "-w" ];
  tags = [ "netgo" ];

  meta = {
    description = "Watch cp.pt for seats on sold-out trains and auto-reserve Green Rail Pass seats";
    homepage = "https://github.com/JoaoTRoxo/cp-seat-watch";
    license = lib.licenses.mit;
    mainProgram = "cp-seat-watch";
    platforms = lib.platforms.linux;
  };
}
