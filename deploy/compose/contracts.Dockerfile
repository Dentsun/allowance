FROM ghcr.io/foundry-rs/foundry:v1.10.1 AS deploy
COPY --chown=foundry:foundry contracts/foundry.toml /home/foundry/contracts/foundry.toml
COPY --chown=foundry:foundry contracts/src /home/foundry/contracts/src
WORKDIR /home/foundry/contracts
RUN forge build
COPY deploy/compose/deploy-token.sh /home/foundry/deploy-token.sh
ENTRYPOINT ["/bin/sh", "/home/foundry/deploy-token.sh"]

FROM deploy AS test
COPY --chown=foundry:foundry contracts/test /home/foundry/contracts/test
COPY --chown=foundry:foundry contracts/lib /home/foundry/contracts/lib
RUN forge build
ENTRYPOINT ["/bin/sh", "-c", "forge fmt --check && forge test"]
