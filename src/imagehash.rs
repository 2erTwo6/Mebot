//! 图片去重使用的 64 位 DCT pHash 与 64 位 dHash。

use crate::model::ImageHash;
use image::imageops::{resize, FilterType};
use image::{DynamicImage, GenericImageView, GrayImage, Luma};

/// 解码图片并计算两种感知哈希。
pub fn decode(data: &[u8]) -> Result<(ImageHash, u32, u32), String> {
    let img = image::load_from_memory(data).map_err(|e| format!("decode image: {}", e))?;
    let (w, h) = (img.width(), img.height());
    let gray = grayscale(&img);
    drop(img);
    let hash = hash_gray(&gray);
    Ok((hash, w, h))
}

/// 从已解码图片计算 pHash 与 dHash。
pub fn compute(img: &DynamicImage) -> Result<ImageHash, String> {
    Ok(hash_gray(&grayscale(img)))
}

fn hash_gray(gray: &GrayImage) -> ImageHash {
    let gray32 = resize(gray, 32, 32, FilterType::Triangle);
    let gray9x8 = resize(gray, 9, 8, FilterType::Triangle);
    ImageHash {
        phash: phash(&gray32, 32),
        dhash: dhash(&gray9x8, 9, 8),
    }
}

// 两种哈希共用一张灰度图。逐像素读取 RGBA，避免分配整张 RGBA 副本。
fn grayscale(img: &DynamicImage) -> GrayImage {
    GrayImage::from_fn(img.width(), img.height(), |x, y| {
        let [r, g, b, _] = img.get_pixel(x, y).0.map(u32::from);
        // 保留原来的 Rec.601 权重及取整方式，兼容数据库中的哈希。
        Luma([((19595 * r + 38470 * g + 7471 * b + 32768) >> 16) as u8])
    })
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
