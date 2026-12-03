import * as THREE from "three";
import { createAsciiRenderer } from "@/components/canvasui/asciiRenderer";
import { scenePalette } from "@/components/canvasui/scenePalette";
import { createHeroFireworks } from "./heroFireworks";
import { REDUCED_MOTION_QUERY } from "@/hooks/use-media-query";
import { watchOnScreen } from "@/lib/on-screen";

const IDLE_AFTER = 2500;
const WAVE_FIRST = 2.5;
const WAVE_EVERY = 18;
const WAVE_FOR = 1.5;
const WAVE_EASE = 0.16;

export function createCloudMascotScene(
  canvas: HTMLCanvasElement,
  stage: HTMLDivElement,
  fireworksCanvas: HTMLCanvasElement,
) {
  const hero = stage.closest("section");
  if (!hero) throw new Error("The cloud mascot requires its hero section.");
  const renderer = createAsciiRenderer(canvas);
  const scene = new THREE.Scene();
  const camera = new THREE.OrthographicCamera(-3, 3, 2.5, -2.5, 0.1, 30);
  camera.position.z = 8;
  const cloud = new THREE.Group();
  const face = new THREE.Group();
  cloud.add(face);
  scene.add(
    cloud,
    new THREE.HemisphereLight(scenePalette.mascotSky, scenePalette.mascotGround, 1.5),
  );
  const light = new THREE.DirectionalLight(scenePalette.mascotKey, 3.5);
  light.position.set(-4, 6, 3);
  scene.add(light);
  const material = new THREE.MeshStandardMaterial({
    color: scenePalette.mascotBody,
    roughness: 0.62,
    metalness: 0,
  });
  const ink = new THREE.MeshBasicMaterial({ color: scenePalette.mascotInk });
  const highlight = new THREE.MeshBasicMaterial({ color: scenePalette.glint });
  const geometries: THREE.BufferGeometry[] = [];

  const outline = new THREE.Path();
  outline.moveTo(36, 52);
  outline.bezierCurveTo(41, 22, 83, 20, 94, 54);
  outline.bezierCurveTo(122, 56, 125, 96, 98, 101);
  outline.lineTo(35, 101);
  outline.bezierCurveTo(6, 101, 3, 60, 36, 52);
  const contour = outline
    .getPoints(100)
    .map((p) => new THREE.Vector2((p.x - 64) / 29, (65 - p.y) / 29));
  const bodyGeometry = new THREE.ExtrudeGeometry(new THREE.Shape(contour), {
    depth: 0.38,
    bevelEnabled: true,
    bevelThickness: 0.42,
    bevelSize: 0.24,
    bevelSegments: 12,
    steps: 1,
  });
  bodyGeometry.translate(0, 0, -0.19);
  geometries.push(bodyGeometry);
  cloud.add(new THREE.Mesh(bodyGeometry, material));

  const eyes: THREE.Group[] = [];
  const happyEyes: THREE.Mesh[] = [];
  const eyeGeometry = new THREE.SphereGeometry(0.16, 24, 20);
  const glintGeometry = new THREE.SphereGeometry(0.046, 16, 12);
  const happyEyeGeometry = new THREE.TubeGeometry(
    new THREE.QuadraticBezierCurve3(
      new THREE.Vector3(-0.15, -0.08, 0),
      new THREE.Vector3(0, 0.19, 0),
      new THREE.Vector3(0.15, -0.08, 0),
    ),
    20,
    0.047,
    8,
    false,
  );
  geometries.push(eyeGeometry, glintGeometry, happyEyeGeometry);
  for (const x of [-0.5, 0.5]) {
    const eye = new THREE.Group();
    const mesh = new THREE.Mesh(eyeGeometry, ink);
    mesh.scale.set(1, 1.35, 0.5);
    eye.position.set(x, -0.17, 0);
    eye.add(mesh);
    const glint = new THREE.Mesh(glintGeometry, highlight);
    glint.position.set(-0.04, 0.07, 0.08);
    eye.add(glint);
    eyes.push(eye);
    face.add(eye);
    const happyEye = new THREE.Mesh(happyEyeGeometry, ink);
    happyEye.position.copy(eye.position);
    happyEyes.push(happyEye);
    face.add(happyEye);
  }
  const smile = new THREE.QuadraticBezierCurve3(
    new THREE.Vector3(-0.19, -0.51, 0),
    new THREE.Vector3(0.01, -0.72, 0),
    new THREE.Vector3(0.23, -0.49, 0),
  );
  const smileGeometry = new THREE.TubeGeometry(smile, 32, 0.045, 10, false);
  geometries.push(smileGeometry);
  const smileMesh = new THREE.Mesh(smileGeometry, ink);
  face.add(smileMesh);
  const laughShape = new THREE.Shape();
  laughShape.moveTo(-0.27, 0.04);
  laughShape.quadraticCurveTo(0, -0.06, 0.27, 0.04);
  laughShape.quadraticCurveTo(0.24, -0.32, 0, -0.32);
  laughShape.quadraticCurveTo(-0.24, -0.32, -0.27, 0.04);
  const laughGeometry = new THREE.ShapeGeometry(laughShape);
  geometries.push(laughGeometry);
  const laugh = new THREE.Mesh(laughGeometry, ink);
  laugh.position.set(0.02, -0.5, 0.05);
  face.add(laugh);
  const surprised = new THREE.Mesh(eyeGeometry, ink);
  surprised.position.set(0.02, -0.6, 0.03);
  surprised.scale.set(0.75, 1, 0.3);
  face.add(surprised);
  face.position.z = 0.64;

  const glove = new THREE.MeshStandardMaterial({ color: scenePalette.glint, roughness: 0.7 });
  const hand = new THREE.Group();
  const palmGeometry = new THREE.SphereGeometry(0.21, 24, 18);
  geometries.push(palmGeometry);
  const digits = [
    { x: -0.2, y: 0.14, length: 0.08, lean: 1.15 },
    { x: -0.12, y: 0.3, length: 0.12, lean: 0.28 },
    { x: 0, y: 0.34, length: 0.15, lean: 0 },
    { x: 0.12, y: 0.3, length: 0.11, lean: -0.28 },
  ].map((digit) => {
    const geometry = new THREE.CapsuleGeometry(0.07, digit.length, 6, 14);
    geometry.translate(0, digit.length / 2, 0);
    geometries.push(geometry);
    return { ...digit, geometry };
  });
  for (const [fill, grow, depth] of [
    [ink, 1.3, -0.08],
    [glove, 1, 0],
  ] as const) {
    const layer = new THREE.Group();
    const palm = new THREE.Mesh(palmGeometry, fill);
    palm.position.y = 0.2;
    palm.scale.set(1, 1.05, 0.5);
    layer.add(palm);
    for (const digit of digits) {
      const mesh = new THREE.Mesh(digit.geometry, fill);
      mesh.position.set(digit.x, digit.y, 0);
      mesh.rotation.z = digit.lean;
      mesh.scale.z = 0.6;
      layer.add(mesh);
    }
    layer.scale.set(grow, grow, grow === 1 ? 1 : 0.3);
    layer.position.set(0, (1 - grow) * 0.22, depth);
    hand.add(layer);
  }
  hand.position.set(1.3, -1.2, 0.85);
  hand.visible = false;
  cloud.add(hand);

  const motion = window.matchMedia(REDUCED_MOTION_QUERY);
  const pointer = new THREE.Vector2();
  const glance = new THREE.Vector2();
  const look = new THREE.Vector2();
  let hovering = false;
  let pointerSeenAt = -Infinity;
  let nextGlanceAt = 0;
  let visible = true;
  let disposed = false;
  let animation = 0;
  let previousTime = 0;
  let elapsed = 0;
  let celebrationAt = -Infinity;
  let celebrationCount = 0;
  let reactionTimer = 0;

  function wander() {
    if (elapsed < nextGlanceAt) return;
    nextGlanceAt = elapsed + 1.4 + Math.random() * 2.6;
    if (glance.lengthSq() > 0.05 && Math.random() < 0.45) glance.set(0, 0);
    else glance.set((Math.random() * 2 - 1) * 0.85, Math.random() * 0.9 - 0.4);
  }

  function draw(delta = 0) {
    const attentive = hovering || performance.now() - pointerSeenAt < IDLE_AFTER;
    if (attentive) glance.set(0, 0);
    else wander();
    if (motion.matches) look.set(0, 0);
    else look.lerp(attentive ? pointer : glance, 1 - Math.exp(-delta * 7));
    cloud.rotation.set(-0.07 - look.y * 0.18, -0.15 + look.x * 0.35, -0.035 + look.x * 0.07);
    cloud.position.y = 0.18 + (motion.matches ? 0 : Math.sin(elapsed * 1.4) * 0.08);
    face.position.x = look.x * 0.085;
    face.position.y = look.y * 0.055;
    const cycle = elapsed % 7.6;
    const blinkAt = (start: number) => {
      const phase = (cycle - start) / 0.24;
      return phase > 0 && phase < 1 ? Math.sin(phase * Math.PI) ** 2 : 0;
    };
    const blink = motion.matches ? 0 : Math.max(blinkAt(2.8), blinkAt(6.5), blinkAt(6.86));
    const age = (performance.now() - celebrationAt) / 1000;
    const celebrating = age < 1.65;
    const surprisedNow = celebrating && age < 0.2 && !motion.matches;
    const laughing = celebrating && !surprisedNow;
    for (const [index, eye] of eyes.entries()) {
      const wink = laughing && celebrationCount % 2 === 0 && index === 0;
      eye.visible = !laughing || wink;
      eye.scale.y = surprisedNow ? 1.3 : 1 - blink * 0.93;
      happyEyes[index].visible = laughing && !wink;
    }
    smileMesh.visible = !celebrating;
    surprised.visible = surprisedNow;
    laugh.visible = laughing;
    cloud.scale.set(1, 1, 1);
    if (celebrating && !motion.matches) {
      const energy = Math.sin((Math.min(age / 0.2, 1) * Math.PI) / 2) * (1 - age / 1.65);
      const chuckle = Math.sin(age * 15) * energy;
      cloud.position.y += Math.abs(Math.sin(age * 7)) * energy * 0.22;
      cloud.rotation.z += chuckle * 0.055;
      cloud.scale.set(1 - chuckle * 0.025, 1 + chuckle * 0.035, 1);
      laugh.scale.y = 1 + chuckle * 0.2;
    } else laugh.scale.y = 1;
    const waveAge = (elapsed - WAVE_FIRST) % WAVE_EVERY;
    hand.visible = !motion.matches && !celebrating && elapsed >= WAVE_FIRST && waveAge < WAVE_FOR;
    if (hand.visible) {
      const reach = Math.sin(
        (Math.min(1, waveAge / WAVE_EASE, (WAVE_FOR - waveAge) / WAVE_EASE) * Math.PI) / 2,
      );
      hand.scale.setScalar(1.35 * reach * (1 + 0.18 * Math.sin(reach * Math.PI)) + 0.01);
      hand.position.y = -1.2 + reach * 0.4;
      hand.rotation.z = -0.15 + Math.sin(waveAge * 22) * 0.3 * reach;
      cloud.rotation.z += reach * 0.045;
      for (const [index, eye] of eyes.entries()) {
        eye.visible = false;
        happyEyes[index].visible = true;
      }
    }
    renderer.render(scene, camera);
  }
  function tick(now: number) {
    if (disposed) return;
    const delta = previousTime ? Math.min((now - previousTime) / 1000, 0.05) : 0;
    previousTime = now;
    elapsed += delta;
    draw(delta);
    animation = requestAnimationFrame(tick);
  }
  function syncMotion() {
    cancelAnimationFrame(animation);
    previousTime = 0;
    if (!visible) celebrationAt = -Infinity;
    if (!disposed && visible && !motion.matches) animation = requestAnimationFrame(tick);
    draw();
  }
  function resize() {
    const { width, height } = canvas.getBoundingClientRect();
    if (!width || !height) return;
    const aspect = width / height;
    const halfHeight = Math.max(2.05, 2.65 / aspect);
    camera.left = -halfHeight * aspect;
    camera.right = halfHeight * aspect;
    camera.top = halfHeight;
    camera.bottom = -halfHeight;
    camera.updateProjectionMatrix();
    renderer.resize(width, height);
    draw();
  }
  function follow(event: PointerEvent) {
    if (event.pointerType === "touch" || motion.matches) return;
    hovering = true;
    const rect = stage.getBoundingClientRect();
    pointer.set(
      THREE.MathUtils.clamp((event.clientX - rect.left - rect.width / 2) / (rect.width / 2), -1, 1),
      THREE.MathUtils.clamp(
        -(event.clientY - rect.top - rect.height / 2) / (rect.height / 2),
        -1,
        1,
      ),
    );
  }
  function reset() {
    pointer.set(0, 0);
    hovering = false;
    pointerSeenAt = performance.now() - IDLE_AFTER + 1200;
  }
  function celebrate(x: number, y: number) {
    celebrationAt = performance.now();
    pointerSeenAt = celebrationAt;
    celebrationCount++;
    const rect = stage.getBoundingClientRect();
    pointer.set(
      THREE.MathUtils.clamp((x - rect.left - rect.width / 2) / (rect.width / 2), -1, 1),
      THREE.MathUtils.clamp(-(y - rect.top - rect.height / 2) / (rect.height / 2), -1, 1),
    );
    window.clearTimeout(reactionTimer);
    reactionTimer = window.setTimeout(() => {
      celebrationAt = -Infinity;
      reset();
      draw();
    }, 1650);
    draw();
  }
  const fireworks = createHeroFireworks(fireworksCanvas, hero, celebrate);
  const resizeObserver = new ResizeObserver(resize);
  resizeObserver.observe(canvas);
  const stopWatching = watchOnScreen(stage, (onScreen) => {
    visible = onScreen;
    syncMotion();
  });
  hero.addEventListener("pointermove", follow);
  hero.addEventListener("pointerleave", reset);
  window.addEventListener("blur", reset);
  motion.addEventListener("change", syncMotion);
  resize();
  syncMotion();
  return {
    dispose() {
      disposed = true;
      cancelAnimationFrame(animation);
      window.clearTimeout(reactionTimer);
      fireworks.dispose();
      resizeObserver.disconnect();
      stopWatching();
      hero.removeEventListener("pointermove", follow);
      hero.removeEventListener("pointerleave", reset);
      window.removeEventListener("blur", reset);
      motion.removeEventListener("change", syncMotion);
      for (const geometry of geometries) geometry.dispose();
      material.dispose();
      glove.dispose();
      ink.dispose();
      highlight.dispose();
      renderer.dispose();
    },
  };
}
