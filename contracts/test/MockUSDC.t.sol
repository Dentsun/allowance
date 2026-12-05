// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.20;

import {Test} from "forge-std/Test.sol";
import {MockUSDC} from "../src/MockUSDC.sol";

contract MockUSDCTest is Test {
    event Transfer(address indexed from, address indexed to, uint256 value);
    event Approval(address indexed owner, address indexed spender, uint256 value);
    event AuthorizationUsed(address indexed authorizer, bytes32 indexed nonce);

    struct Auth {
        address from;
        address to;
        uint256 value;
        uint256 validAfter;
        uint256 validBefore;
        bytes32 nonce;
    }

    bytes32 constant TYPEHASH = 0x7c7c6cdb67a18743f49ec6fa9b35f50d52ed05cbed4cc592e13b44501c1a2267;
    bytes32 constant DOMAIN_TYPEHASH = 0x8b73c3c69bb8fe3d512ecc4cf759cc79239f7b179b0ffacaa9a75d522b39400f;
    bytes32 constant NAME_HASH = 0xd6aca1be9729c13d677335161321649cccae6a591554772516700f986f942eaa;
    bytes32 constant VERSION_HASH = 0xad7c5bef027816a800da1736444fb58a807ef4c9603b7848673f7e3a68eb14a5;

    uint256 constant ALICE_FUNDS = 1_000_000_000;
    uint256 constant VALID_AFTER = 1_000;
    uint256 constant VALID_BEFORE = 2_000;
    uint256 constant NOW = 1_500;

    MockUSDC token;
    address alice;
    uint256 alicePk;
    address bob = makeAddr("bob");
    address carol = makeAddr("carol");

    function setUp() public {
        token = new MockUSDC();
        (alice, alicePk) = makeAddrAndKey("alice");
        token.mint(alice, ALICE_FUNDS);
        vm.warp(NOW);
    }

    function _auth() internal view returns (Auth memory) {
        return Auth({
            from: alice,
            to: bob,
            value: 250_000,
            validAfter: VALID_AFTER,
            validBefore: VALID_BEFORE,
            nonce: keccak256("nonce-1")
        });
    }

    function _domain(bytes32 nameHash, bytes32 versionHash, uint256 chainId, address verifyingContract)
        internal
        pure
        returns (bytes32)
    {
        return keccak256(abi.encode(DOMAIN_TYPEHASH, nameHash, versionHash, chainId, verifyingContract));
    }

    function _digest(bytes32 domainSeparator, Auth memory a) internal pure returns (bytes32) {
        bytes32 structHash =
            keccak256(abi.encode(TYPEHASH, a.from, a.to, a.value, a.validAfter, a.validBefore, a.nonce));
        return keccak256(abi.encodePacked("\x19\x01", domainSeparator, structHash));
    }

    function _signWith(uint256 pk, bytes32 domainSeparator, Auth memory a)
        internal
        pure
        returns (uint8 v, bytes32 r, bytes32 s)
    {
        return vm.sign(pk, _digest(domainSeparator, a));
    }

    function _sign(uint256 pk, Auth memory a) internal view returns (uint8, bytes32, bytes32) {
        return _signWith(pk, token.DOMAIN_SEPARATOR(), a);
    }

    function _submit(Auth memory a, uint8 v, bytes32 r, bytes32 s) internal {
        token.transferWithAuthorization(a.from, a.to, a.value, a.validAfter, a.validBefore, a.nonce, v, r, s);
    }

    // Metadata and domain

    function test_Metadata() public view {
        assertEq(token.name(), "USDC");
        assertEq(token.symbol(), "USDC");
        assertEq(token.decimals(), 6);
        assertEq(token.version(), "2");
    }

    function test_TypeHashMatchesEIP3009() public view {
        assertEq(token.TRANSFER_WITH_AUTHORIZATION_TYPEHASH(), TYPEHASH);
        assertEq(
            TYPEHASH,
            keccak256(
                "TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"
            )
        );
        assertEq(MockUSDC.transferWithAuthorization.selector, bytes4(0xe3ee160e), "selector must match Circle's USDC");
    }

    function test_DomainSeparatorMatchesEIP712() public view {
        assertEq(token.DOMAIN_SEPARATOR(), _domain(NAME_HASH, VERSION_HASH, block.chainid, address(token)));
    }

    function test_DomainSeparatorFollowsChainId() public {
        bytes32 before_ = token.DOMAIN_SEPARATOR();
        vm.chainId(84532);
        assertTrue(token.DOMAIN_SEPARATOR() != before_);
        assertEq(token.DOMAIN_SEPARATOR(), _domain(NAME_HASH, VERSION_HASH, 84532, address(token)));
    }

    // ERC-20

    function test_MintIsOpenToAnyone() public {
        address stranger = makeAddr("stranger");
        uint256 supplyBefore = token.totalSupply();
        vm.expectEmit(true, true, false, true, address(token));
        emit Transfer(address(0), bob, 42);
        vm.prank(stranger);
        token.mint(bob, 42);
        assertEq(token.balanceOf(bob), 42);
        assertEq(token.totalSupply(), supplyBefore + 42);
    }

    function test_Transfer() public {
        vm.expectEmit(true, true, false, true, address(token));
        emit Transfer(alice, bob, 100);
        vm.prank(alice);
        assertTrue(token.transfer(bob, 100));
        assertEq(token.balanceOf(alice), ALICE_FUNDS - 100);
        assertEq(token.balanceOf(bob), 100);
    }

    function test_RevertWhen_TransferExceedsBalance() public {
        vm.prank(alice);
        vm.expectRevert(MockUSDC.InsufficientBalance.selector);
        token.transfer(bob, ALICE_FUNDS + 1);
    }

    function test_ApproveAndTransferFrom() public {
        vm.expectEmit(true, true, false, true, address(token));
        emit Approval(alice, bob, 300);
        vm.prank(alice);
        assertTrue(token.approve(bob, 300));
        assertEq(token.allowance(alice, bob), 300);

        vm.prank(bob);
        assertTrue(token.transferFrom(alice, carol, 200));
        assertEq(token.allowance(alice, bob), 100);
        assertEq(token.balanceOf(carol), 200);
        assertEq(token.balanceOf(alice), ALICE_FUNDS - 200);
    }

    function test_RevertWhen_TransferFromExceedsAllowance() public {
        vm.prank(alice);
        token.approve(bob, 300);
        vm.prank(bob);
        vm.expectRevert(MockUSDC.InsufficientAllowance.selector);
        token.transferFrom(alice, carol, 301);
    }

    function test_RevertWhen_RecipientIsZeroAddress() public {
        vm.prank(alice);
        vm.expectRevert(MockUSDC.InvalidRecipient.selector);
        token.transfer(address(0), 1);

        vm.prank(alice);
        token.approve(bob, 1);
        vm.prank(bob);
        vm.expectRevert(MockUSDC.InvalidRecipient.selector);
        token.transferFrom(alice, address(0), 1);

        Auth memory a = _auth();
        a.to = address(0);
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        vm.expectRevert(MockUSDC.InvalidRecipient.selector);
        _submit(a, v, r, s);
        assertFalse(token.authorizationState(alice, a.nonce));
        assertEq(token.balanceOf(alice), ALICE_FUNDS);
    }

    // transferWithAuthorization

    function test_TransferWithAuthorization_MovesFundsAndMarksNonceUsed() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        assertFalse(token.authorizationState(alice, a.nonce));

        vm.expectEmit(true, true, false, false, address(token));
        emit AuthorizationUsed(alice, a.nonce);
        vm.expectEmit(true, true, false, true, address(token));
        emit Transfer(alice, bob, a.value);
        vm.prank(carol);
        _submit(a, v, r, s);

        assertEq(token.balanceOf(alice), ALICE_FUNDS - a.value);
        assertEq(token.balanceOf(bob), a.value);
        assertEq(token.balanceOf(carol), 0);
        assertTrue(token.authorizationState(alice, a.nonce));
    }

    function test_RevertWhen_AuthorizationReplayed() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        _submit(a, v, r, s);

        vm.expectRevert(MockUSDC.AuthorizationAlreadyUsed.selector);
        _submit(a, v, r, s);

        assertEq(token.balanceOf(bob), a.value);
        assertEq(token.balanceOf(alice), ALICE_FUNDS - a.value);
    }

    function test_SameNonceFromAnotherSignerIsIndependent() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        _submit(a, v, r, s);

        (address dave, uint256 davePk) = makeAddrAndKey("dave");
        token.mint(dave, a.value);
        Auth memory b = _auth();
        b.from = dave;
        (v, r, s) = _sign(davePk, b);
        _submit(b, v, r, s);

        assertTrue(token.authorizationState(alice, a.nonce));
        assertTrue(token.authorizationState(dave, a.nonce));
        assertEq(token.balanceOf(bob), 2 * a.value);
    }

    function test_RevertWhen_AuthorizationNotYetValid() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        vm.warp(VALID_AFTER);
        vm.expectRevert(MockUSDC.AuthorizationNotYetValid.selector);
        _submit(a, v, r, s);
    }

    function test_TransferWithAuthorization_ValidOneSecondAfterValidAfter() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        vm.warp(VALID_AFTER + 1);
        _submit(a, v, r, s);
        assertEq(token.balanceOf(bob), a.value);
    }

    function test_RevertWhen_AuthorizationExpired() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        vm.warp(VALID_BEFORE);
        vm.expectRevert(MockUSDC.AuthorizationExpired.selector);
        _submit(a, v, r, s);
    }

    function test_TransferWithAuthorization_ValidOneSecondBeforeValidBefore() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        vm.warp(VALID_BEFORE - 1);
        _submit(a, v, r, s);
        assertEq(token.balanceOf(bob), a.value);
    }

    function test_RevertWhen_SignedByAnotherKey() public {
        Auth memory a = _auth();
        (, uint256 otherPk) = makeAddrAndKey("mallory");
        (uint8 v, bytes32 r, bytes32 s) = _sign(otherPk, a);
        vm.expectRevert(MockUSDC.InvalidSignature.selector);
        _submit(a, v, r, s);
    }

    function test_RevertWhen_AnyFieldIsTampered() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);

        Auth memory t = _auth();
        t.from = carol;
        _expectInvalid(t, v, r, s);

        t = _auth();
        t.to = carol;
        _expectInvalid(t, v, r, s);

        t = _auth();
        t.value = a.value - 1;
        _expectInvalid(t, v, r, s);

        t = _auth();
        t.validAfter = a.validAfter - 1;
        _expectInvalid(t, v, r, s);

        t = _auth();
        t.validBefore = a.validBefore + 1;
        _expectInvalid(t, v, r, s);

        t = _auth();
        t.nonce = a.nonce ^ bytes32(uint256(1));
        _expectInvalid(t, v, r, s);
    }

    function test_RevertWhen_SignedForAnotherDomain() public {
        Auth memory a = _auth();
        bytes32[4] memory domains = [
            _domain(keccak256("USD Coin"), VERSION_HASH, block.chainid, address(token)),
            _domain(NAME_HASH, keccak256("1"), block.chainid, address(token)),
            _domain(NAME_HASH, VERSION_HASH, 84532, address(token)),
            _domain(NAME_HASH, VERSION_HASH, block.chainid, address(new MockUSDC()))
        ];
        for (uint256 i = 0; i < domains.length; i++) {
            (uint8 v, bytes32 r, bytes32 s) = _signWith(alicePk, domains[i], a);
            _expectInvalid(a, v, r, s);
        }
    }

    function test_RevertWhen_SignatureIsMalleated() public {
        Auth memory a = _auth();
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        bytes32 twinS = bytes32(SECP256K1_ORDER - uint256(s));
        uint8 twinV = v == 27 ? 28 : 27;
        assertEq(
            ecrecover(_digest(token.DOMAIN_SEPARATOR(), a), twinV, r, twinS), alice, "twin must be a valid signature"
        );
        _expectInvalid(a, twinV, r, twinS);
    }

    function test_RevertWhen_FromIsZeroAddress() public {
        Auth memory a = _auth();
        a.from = address(0);
        assertEq(ecrecover(_digest(token.DOMAIN_SEPARATOR(), a), 27, bytes32(0), bytes32(uint256(1))), address(0));
        _expectInvalid(a, 27, bytes32(0), bytes32(uint256(1)));
    }

    function test_RevertWhen_VIsNot27Or28() public {
        Auth memory a = _auth();
        (, bytes32 r, bytes32 s) = _sign(alicePk, a);
        _expectInvalid(a, 0, r, s);
        _expectInvalid(a, 1, r, s);
    }

    function test_RevertWhen_AuthorizationExceedsBalance_NonceStaysUnused() public {
        Auth memory a = _auth();
        a.value = ALICE_FUNDS + 1;
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        vm.expectRevert(MockUSDC.InsufficientBalance.selector);
        _submit(a, v, r, s);
        assertFalse(token.authorizationState(alice, a.nonce));

        token.mint(alice, 1);
        _submit(a, v, r, s);
        assertTrue(token.authorizationState(alice, a.nonce));
        assertEq(token.balanceOf(bob), a.value);
    }

    function test_TransferWithAuthorization_ToSelfLeavesBalanceUnchanged() public {
        Auth memory a = _auth();
        a.to = alice;
        (uint8 v, bytes32 r, bytes32 s) = _sign(alicePk, a);
        _submit(a, v, r, s);
        assertEq(token.balanceOf(alice), ALICE_FUNDS);
        assertEq(token.totalSupply(), ALICE_FUNDS);
        assertTrue(token.authorizationState(alice, a.nonce));
    }

    function testFuzz_TransferWithAuthorization(uint256 pk, address to, uint256 value, bytes32 nonce) public {
        vm.assume(to != address(0));
        pk = bound(pk, 1, SECP256K1_ORDER - 1);
        value = bound(value, 0, type(uint128).max);
        address from = vm.addr(pk);
        token.mint(from, value);
        uint256 supply = token.totalSupply();
        uint256 fromBefore = token.balanceOf(from);
        uint256 toBefore = token.balanceOf(to);

        Auth memory a =
            Auth({from: from, to: to, value: value, validAfter: 0, validBefore: type(uint256).max, nonce: nonce});
        (uint8 v, bytes32 r, bytes32 s) = _sign(pk, a);
        _submit(a, v, r, s);

        if (to == from) {
            assertEq(token.balanceOf(from), fromBefore);
        } else {
            assertEq(token.balanceOf(from), fromBefore - value);
            assertEq(token.balanceOf(to), toBefore + value);
        }
        assertTrue(token.authorizationState(from, nonce));
        assertEq(token.totalSupply(), supply);
    }

    function _expectInvalid(Auth memory a, uint8 v, bytes32 r, bytes32 s) internal {
        vm.expectRevert(MockUSDC.InvalidSignature.selector);
        _submit(a, v, r, s);
    }
}
