//! 图片去重使用的 64 位 DCT pHash 与 64 位 dHash。

use crate::model::ImageHash;
use image::imageops::{resize, FilterType};
use image::{DynamicImage, GrayImage};

/// 解码图片并计算两种感知哈希。
pub fn decode(data: &[u8]) -> Result<(ImageHash, u32, u32), String> {
    let img = image::load_from_memory(data).map_err(|e| format!("decode image: {}", e))?;
    let (w, h) = (img.width(), img.height());
    let hash = compute(&img)?;
    Ok((hash, w, h))
}

/// 从已解码图片计算 pHash 与 dHash。
pub fn compute(img: &DynamicImage) -> Result<ImageHash, String> {
    let gray32 = grayscale(img, 32, 32);
    let gray9x8 = grayscale(img, 9, 8);
    Ok(ImageHash {
        phash: phash(&gray32, 32),
        dhash: dhash(&gray9x8, 9, 8),
    })
}

fn grayscale(img: &DynamicImage, w: u32, h: u32) -> GrayImage {
    let rgba = img.to_rgba8();
    let mut src = GrayImage::new(rgba.width(), rgba.height());
    for (dst, px) in src.pixels_mut().zip(rgba.pixels()) {
        let r = px[0] as u32;
        let g = px[1] as u32;
        let b = px[2] as u32;
        // 对 8 位 RGB 使用 Rec.601 权重计算灰度。
        let y = (19595 * r + 38470 * g + 7471 * b + 32768) >> 16;
        dst.0[0] = y.min(255) as u8;
    }
    resize(&src, w, h, FilterType::Triangle)
}

/// 取 8x8 最低频 DCT 系数（不含 DC），以中位数为阈值生成哈希位。
fn phash(img: &GrayImage, n: usize) -> u64 {
    let mut pix = vec![0.0f64; n * n];
    for y in 0..n {
        for x in 0..n {
            pix[y * n + x] = img.get_pixel(x as u32, y as u32).0[0] as f64;
        }
    }
    let mut cos = [[0.0f64; 32]; 8];
    for (u, row) in cos.iter_mut().enumerate() {
        for (x, value) in row.iter_mut().take(n).enumerate() {
            *value = (((2 * x + 1) * u) as f64 * std::f64::consts::PI / (2.0 * n as f64)).cos();
        }
    }
    let mut coeffs = Vec::with_capacity(63);
    for u in 0..8 {
        for v in 0..8 {
            if u == 0 && v == 0 {
                continue;
            }
            let mut sum = 0.0f64;
            for y in 0..n {
                for x in 0..n {
                    sum += pix[y * n + x] * cos[u][x] * cos[v][y];
                }
            }
            coeffs.push(sum);
        }
    }
    let median = median_of(&coeffs);
    let mut hash = 0u64;
    for (i, c) in coeffs.iter().enumerate() {
        if *c > median {
            hash |= 1u64 << i;
        }
    }
    hash
}

fn median_of(values: &[f64]) -> f64 {
    if values.is_empty() {
        return 0.0;
    }
    let mut cp = values.to_vec();
    cp.sort_by(|a, b| a.total_cmp(b));
    let mid = cp.len() / 2;
    if cp.len() % 2 == 0 {
        (cp[mid - 1] + cp[mid]) / 2.0
    } else {
        cp[mid]
    }
}

fn dhash(img: &GrayImage, w: usize, h: usize) -> u64 {
    let mut hash = 0u64;
    let mut bit = 0u32;
    for y in 0..h {
        for x in 0..w - 1 {
            let left = img.get_pixel(x as u32, y as u32).0[0];
            let right = img.get_pixel((x + 1) as u32, y as u32).0[0];
            if left > right {
                hash |= 1u64 << bit;
            }
            bit += 1;
        }
    }
    hash
}

/// 两个 64 位哈希的汉明距离。
pub fn distance(a: u64, b: u64) -> u32 {
    (a ^ b).count_ones()
}
